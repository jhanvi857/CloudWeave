package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"cloudWeave/internal/metadata"
	"cloudWeave/internal/vectorclock"
)

// AntiEntropyReconciler periodically synchronizes metadata manifests with peer nodes to reconcile partitions or downtime.
type AntiEntropyReconciler struct {
	metaStore     *metadata.Store
	membership    *Membership
	localAddr     string
	httpClient    *http.Client
	clusterSecret string
	interval      time.Duration
	stopChan      chan struct{}
	mu            sync.Mutex
}

// NewAntiEntropyReconciler initializes a new AntiEntropyReconciler.
func NewAntiEntropyReconciler(metaStore *metadata.Store, membership *Membership, localAddr string, interval time.Duration) *AntiEntropyReconciler {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &AntiEntropyReconciler{
		metaStore:  metaStore,
		membership: membership,
		localAddr:  localAddr,
		interval:   interval,
		httpClient: &http.Client{Timeout: 5 * time.Second},
		stopChan:   make(chan struct{}),
	}
}

func (a *AntiEntropyReconciler) SetHTTPClient(client *http.Client) {
	if client != nil {
		a.httpClient = client
	}
}

func (a *AntiEntropyReconciler) SetClusterSecret(secret string) {
	a.clusterSecret = secret
}

func (a *AntiEntropyReconciler) Start() {
	ticker := time.NewTicker(a.interval)
	go func() {
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				_ = a.SyncOnce(ctx)
				cancel()
			case <-a.stopChan:
				ticker.Stop()
				return
			}
		}
	}()
}

func (a *AntiEntropyReconciler) Stop() {
	close(a.stopChan)
}

// SyncOnce performs a full anti-entropy sync cycle against all active peer nodes.
func (a *AntiEntropyReconciler) SyncOnce(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.membership == nil || a.metaStore == nil {
		return nil
	}

	peers := a.membership.GetActiveNodes()
	for _, peer := range peers {
		if peer == a.localAddr || peer == "" {
			continue
		}

		manifests, err := a.fetchPeerManifests(ctx, peer)
		if err != nil {
			log.Printf("[AntiEntropy] Failed to fetch manifests from peer %s: %v", peer, err)
			continue
		}
		// Repair missed broadcasts in both directions, including deletes. A tombstone
		// left only on this node must eventually reach peers that were unavailable.
		for key, localM := range a.metaStore.GetAllManifests() {
			remoteM, found := manifests[key]
			if !found || (localM.Version != nil && (remoteM.Version == nil || localM.Version.Compare(remoteM.Version) == vectorclock.After)) {
				if err := a.pushManifest(ctx, peer, localM); err != nil {
					log.Printf("[AntiEntropy] Failed to push manifest %s to %s: %v", key, peer, err)
				}
			}
		}

		for _, remoteM := range manifests {
			if remoteM.Deleted {
				localM, found := a.metaStore.LookupScoped(remoteM.Namespace, remoteM.FileID)
				if !found || remoteM.Version == nil || localM.Version == nil || remoteM.Version.Compare(localM.Version) == vectorclock.After {
					_ = a.metaStore.RecordPlacement(remoteM)
				}
				continue
			}
			localM, found := a.metaStore.LookupScoped(remoteM.Namespace, remoteM.FileID)
			if !found {
				_ = a.metaStore.RecordPlacement(remoteM)
				log.Printf("[AntiEntropy] Reconciled missing manifest for %s/%s from peer %s", remoteM.Namespace, remoteM.FileID, peer)
			} else {
				shouldUpdate := false
				if remoteM.Version != nil && localM.Version != nil {
					rel := remoteM.Version.Compare(localM.Version)
					if rel == vectorclock.After {
						shouldUpdate = true
					} else if rel == vectorclock.Concurrent {
						shouldUpdate = len(remoteM.Versions) > len(localM.Versions) || remoteM.VersionID > localM.VersionID
					}
				} else {
					shouldUpdate = len(remoteM.Versions) > len(localM.Versions) || (remoteM.VersionID != "" && remoteM.VersionID != localM.VersionID)
				}
				if shouldUpdate {
					_ = a.metaStore.RecordPlacement(remoteM)
				}
			}
		}
	}
	return nil
}

func (a *AntiEntropyReconciler) pushManifest(ctx context.Context, peer string, manifest metadata.Manifest) error {
	body, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer+"/internal/manifest", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if a.clusterSecret != "" {
		req.Header.Set("X-Cluster-Secret", a.clusterSecret)
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("peer returned status %d", resp.StatusCode)
	}
	return nil
}

func (a *AntiEntropyReconciler) fetchPeerManifests(ctx context.Context, peerAddr string) (map[string]metadata.Manifest, error) {
	url := peerAddr + "/internal/manifest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	if a.clusterSecret != "" {
		req.Header.Set("X-Cluster-Secret", a.clusterSecret)
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("peer %s returned status %d", peerAddr, resp.StatusCode)
	}

	var manifests map[string]metadata.Manifest
	if err := json.NewDecoder(resp.Body).Decode(&manifests); err != nil {
		return nil, fmt.Errorf("decoding peer manifests: %w", err)
	}
	return manifests, nil
}
