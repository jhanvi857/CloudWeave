package replication

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"sort"
	"sync"
	"time"

	"cloudWeave/internal/erasure"
	"cloudWeave/internal/metadata"
	"cloudWeave/internal/metrics"
	"cloudWeave/internal/ring"
	"cloudWeave/internal/storage"
	"cloudWeave/internal/transport"
)

type RepairManager struct {
	metaStore  *metadata.Store
	ring       *ring.Ring
	N          int
	localAddr  string
	localStore *storage.DiskStore

	httpClient    *http.Client
	clusterSecret string
	storageMode   string
	K, M          int

	mu sync.Mutex
}

func (rm *RepairManager) SetStorageMode(mode string, k, m int) {
	rm.storageMode = mode
	rm.K = k
	rm.M = m
}

func NewRepairManager(meta *metadata.Store, r *ring.Ring, n int, localAddr string, localStore *storage.DiskStore) *RepairManager {
	if n <= 0 {
		n = 3
	}
	return &RepairManager{
		metaStore:  meta,
		ring:       r,
		N:          n,
		localAddr:  localAddr,
		localStore: localStore,
	}
}

func (rm *RepairManager) SetHTTPClient(client *http.Client) {
	rm.httpClient = client
}

func (rm *RepairManager) SetClusterSecret(secret string) {
	rm.clusterSecret = secret
}

// RepairDeadNode scans all manifests for chunks stored on deadNodeAddr, finds surviving replicas, and replicates to missing target nodes.
func (rm *RepairManager) RepairDeadNode(deadNodeAddr string) (int, error) {
	rm.mu.Lock()
	defer rm.mu.Unlock()

	manifests := rm.metaStore.GetAllManifests()
	repairedCount := 0

	for _, m := range manifests {
		if m.Deleted {
			continue
		}
		for chunkID, locs := range m.ChunkLocations {
			if rm.storageMode == "erasure" {
				count, err := rm.repairErasureChunk(chunkID, locs, deadNodeAddr)
				if err != nil {
					log.Printf("[Repair] Erasure repair for %s failed: %v", chunkID, err)
				}
				repairedCount += count
				continue
			}
			// Check if deadNodeAddr was holding this chunk
			hasDead := false
			var aliveLocs []string
			for _, loc := range locs {
				if loc == deadNodeAddr {
					hasDead = true
				} else {
					aliveLocs = append(aliveLocs, loc)
				}
			}

			if !hasDead && len(aliveLocs) >= rm.N {
				continue // No dead node involvement and already fully replicated
			}

			// Get current target nodes from Ring
			targetNodes := rm.ring.GetNodesForKey(chunkID, rm.N)
			if len(targetNodes) == 0 {
				continue
			}

			// Find missing nodes that need the chunk
			var neededTargets []string
			for _, target := range targetNodes {
				alreadyHas := false
				for _, alive := range aliveLocs {
					if alive == target {
						alreadyHas = true
						break
					}
				}
				if !alreadyHas {
					neededTargets = append(neededTargets, target)
				}
			}

			if len(aliveLocs) == 0 || len(neededTargets) == 0 {
				// No surviving replica available to copy from, or no target node needed
				continue
			}

			// Deterministic repair coordinator election:
			// Lexicographically sort alive survivors so every node independently agrees on the primary coordinator (aliveLocs[0]).
			// This prevents all surviving nodes from launching duplicate transfers simultaneously regardless of map traversal order.
			sort.Strings(aliveLocs)
			if rm.localAddr != "" && len(aliveLocs) > 0 && aliveLocs[0] != rm.localAddr {
				continue
			}

			// Read chunk from first available surviving node
			chunkData, err := rm.fetchChunkFromSurvivors(chunkID, aliveLocs)
			if err != nil {
				log.Printf("[Repair] Failed to fetch chunk %s from survivors %v: %v", chunkID, aliveLocs, err)
				continue
			}

			// Replicate to needed targets
			var newLocations []string
			newLocations = append(newLocations, aliveLocs...)

			for _, targetNode := range neededTargets {
				err := rm.writeChunkToNode(chunkID, chunkData, targetNode)
				if err == nil {
					newLocations = append(newLocations, targetNode)
					repairedCount++
					log.Printf("[Repair] Successfully re-replicated chunk %s to target %s", chunkID, targetNode)
				} else {
					log.Printf("[Repair] Failed to re-replicate chunk %s to target %s: %v", chunkID, targetNode, err)
				}
			}

			// Update MetadataStore
			rm.metaStore.UpdateChunkLocations(chunkID, newLocations)
		}
	}

	metrics.AddRepairedChunks(repairedCount)
	return repairedCount, nil
}

func (rm *RepairManager) repairErasureChunk(chunkID string, oldLocations []string, deadNode string) (int, error) {
	k, m := rm.K, rm.M
	if k <= 0 {
		k = 4
	}
	if m <= 0 {
		m = 2
	}
	targets := rm.ring.GetNodesForKey(chunkID, k+m)
	if len(targets) < k || len(oldLocations) < k {
		return 0, fmt.Errorf("only %d target nodes and %d previous shard locations; need %d", len(targets), len(oldLocations), k)
	}
	enc, err := erasure.NewEncoder(k, m)
	if err != nil {
		return 0, err
	}
	available := make(map[int][]byte)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i := 0; i < k+m; i++ {
		node := oldLocations[i%len(oldLocations)]
		if node == deadNode {
			continue
		}
		var data []byte
		if node == rm.localAddr && rm.localStore != nil {
			data, err = rm.localStore.Get(fmt.Sprintf("%s.s%d", chunkID, i))
		} else {
			data, err = transport.NewClientWithHTTPClientAndSecret(node, rm.httpClient, rm.clusterSecret).GetChunk(ctx, fmt.Sprintf("%s.s%d", chunkID, i))
		}
		if err == nil {
			available[i] = data
		}
	}
	if len(available) < k {
		return 0, fmt.Errorf("found %d surviving shards, need %d", len(available), k)
	}
	payload, err := enc.Reconstruct(available, 0)
	if err != nil {
		return 0, err
	}
	shards, err := enc.Encode(payload)
	if err != nil {
		return 0, err
	}
	repaired := 0
	updatedLocations := make([]string, k+m)
	for i := 0; i < k+m; i++ {
		node := targets[i%len(targets)]
		updatedLocations[i] = node
		if node == oldLocations[i%len(oldLocations)] && node != deadNode {
			continue
		}
		if err := rm.writeChunkToNode(fmt.Sprintf("%s.s%d", chunkID, i), shards[i].Data, node); err != nil {
			return repaired, err
		}
		repaired++
	}
	rm.metaStore.UpdateChunkLocations(chunkID, updatedLocations)
	return repaired, nil
}

func (rm *RepairManager) fetchChunkFromSurvivors(chunkID string, survivors []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	for _, s := range survivors {
		if s == rm.localAddr && rm.localStore != nil {
			data, err := rm.localStore.Get(chunkID)
			if err == nil {
				return data, nil
			}
		} else {
			client := transport.NewClientWithHTTPClientAndSecret(s, rm.httpClient, rm.clusterSecret)
			data, err := client.GetChunk(ctx, chunkID)
			if err == nil {
				return data, nil
			}
		}
	}
	return nil, fmt.Errorf("unable to retrieve chunk %s from any surviving node", chunkID)
}

func (rm *RepairManager) writeChunkToNode(chunkID string, data []byte, targetNode string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if targetNode == rm.localAddr && rm.localStore != nil {
		return rm.localStore.Put(chunkID, data)
	}

	client := transport.NewClientWithHTTPClientAndSecret(targetNode, rm.httpClient, rm.clusterSecret)
	return client.PutChunk(ctx, chunkID, data)
}
