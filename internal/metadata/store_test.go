package metadata

import (
	"testing"
)

func TestDeleteRetainsAntiEntropyTombstone(t *testing.T) {
	store := NewStore()
	if err := store.RecordPlacement(Manifest{Namespace: "bucket", FileID: "key", ChunkIDs: []string{"chunk"}}); err != nil {
		t.Fatal(err)
	}
	if !store.DeleteScoped("bucket", "key") {
		t.Fatal("delete failed")
	}
	if _, ok := store.LookupScoped("bucket", "key"); ok {
		t.Fatal("deleted key remains visible")
	}
	manifests := store.GetAllManifests()
	m, ok := manifests[ScopedKey("bucket", "key")]
	if !ok || !m.Deleted {
		t.Fatal("delete tombstone missing from replication snapshot")
	}
}

func TestMetadataStore_RecordAndLookup(t *testing.T) {
	store := NewStore()

	m := Manifest{
		FileID:   "file-1",
		Size:     1024,
		ChunkIDs: []string{"chunk-a", "chunk-b"},
		ChunkLocations: map[string][]string{
			"chunk-a": {"node1", "node2"},
			"chunk-b": {"node2", "node3"},
		},
	}

	if err := store.RecordPlacement(m); err != nil {
		t.Fatalf("failed to record placement: %v", err)
	}

	got, found := store.Lookup("file-1")
	if !found {
		t.Fatalf("expected file-1 to be found")
	}

	if got.FileID != m.FileID || got.Size != m.Size || len(got.ChunkIDs) != 2 {
		t.Errorf("manifest mismatch: got %+v, want %+v", got, m)
	}

	// Verify deep copy / clone
	m.ChunkLocations["chunk-a"][0] = "mutated"
	gotAfterMutation, _ := store.Lookup("file-1")
	if gotAfterMutation.ChunkLocations["chunk-a"][0] == "mutated" {
		t.Errorf("store did not isolate internal memory from external mutations")
	}
}

func TestMetadataStore_UpdateChunkLocations(t *testing.T) {
	store := NewStore()

	m := Manifest{
		FileID:   "doc.txt",
		Size:     500,
		ChunkIDs: []string{"c1"},
		ChunkLocations: map[string][]string{
			"c1": {"node1"},
		},
	}
	_ = store.RecordPlacement(m)

	store.UpdateChunkLocations("c1", []string{"node1", "node2", "node3"})

	got, _ := store.Lookup("doc.txt")
	locs := got.ChunkLocations["c1"]
	if len(locs) != 3 || locs[1] != "node2" {
		t.Errorf("expected updated locations [node1 node2 node3], got %v", locs)
	}
}

func TestMetadataStore_Delete(t *testing.T) {
	store := NewStore()
	m := Manifest{FileID: "temp.bin", ChunkLocations: map[string][]string{}}
	_ = store.RecordPlacement(m)

	if !store.Delete("temp.bin") {
		t.Errorf("expected delete to return true")
	}

	if _, found := store.Lookup("temp.bin"); found {
		t.Errorf("expected deleted file to not be found")
	}
}

func TestMetadataStore_NamespacesAndMetadata(t *testing.T) {
	store := NewStore()

	m1 := Manifest{
		Namespace:   "tenant-a",
		FileID:      "report.pdf",
		Size:        1024,
		ContentType: "application/pdf",
		Metadata: map[string]string{
			"Author": "Alice",
		},
		ChunkIDs:       []string{"c1"},
		ChunkLocations: map[string][]string{"c1": {"n1"}},
	}
	m2 := Manifest{
		Namespace:   "tenant-b",
		FileID:      "report.pdf",
		Size:        2048,
		ContentType: "text/plain",
		Metadata: map[string]string{
			"Author": "Bob",
		},
		ChunkIDs:       []string{"c2"},
		ChunkLocations: map[string][]string{"c2": {"n2"}},
	}

	if err := store.RecordPlacement(m1); err != nil {
		t.Fatalf("failed to record m1: %v", err)
	}
	if err := store.RecordPlacement(m2); err != nil {
		t.Fatalf("failed to record m2: %v", err)
	}

	// LookupScoped tenant-a
	gotA, foundA := store.LookupScoped("tenant-a", "report.pdf")
	if !foundA || gotA.Size != 1024 || gotA.ContentType != "application/pdf" || gotA.Metadata["Author"] != "Alice" {
		t.Errorf("mismatch for tenant-a: %+v", gotA)
	}

	// LookupScoped tenant-b
	gotB, foundB := store.LookupScoped("tenant-b", "report.pdf")
	if !foundB || gotB.Size != 2048 || gotB.ContentType != "text/plain" || gotB.Metadata["Author"] != "Bob" {
		t.Errorf("mismatch for tenant-b: %+v", gotB)
	}

	// Delete tenant-a should not delete tenant-b
	if !store.DeleteScoped("tenant-a", "report.pdf") {
		t.Errorf("expected DeleteScoped tenant-a to succeed")
	}
	if _, found := store.LookupScoped("tenant-a", "report.pdf"); found {
		t.Errorf("tenant-a object should be deleted")
	}
	if _, found := store.LookupScoped("tenant-b", "report.pdf"); !found {
		t.Errorf("tenant-b object should still exist")
	}
}

func TestMetadataStore_VectorClockAdvancementAndMerging(t *testing.T) {
	storeA := NewStore()
	storeA.SetNodeID("nodeA")

	storeB := NewStore()
	storeB.SetNodeID("nodeB")

	m := Manifest{
		FileID:   "shared-doc.txt",
		Size:     100,
		ChunkIDs: []string{"chunk-1"},
	}

	// 1. nodeA records placement
	if err := storeA.RecordPlacement(m); err != nil {
		t.Fatalf("failed to record m on nodeA: %v", err)
	}

	recA, _ := storeA.Lookup("shared-doc.txt")
	if recA.Version == nil {
		t.Fatalf("expected recA to have an active vector clock")
	}
	if recA.Version.Get("nodeA") != 1 {
		t.Errorf("expected nodeA count to be 1, got %d", recA.Version.Get("nodeA"))
	}

	// 2. nodeB records second placement based on recA
	recA.Size = 200
	if err := storeB.RecordPlacement(recA); err != nil {
		t.Fatalf("failed to record updated manifest on nodeB: %v", err)
	}

	recB, _ := storeB.Lookup("shared-doc.txt")
	if recB.Version.Get("nodeA") != 1 || recB.Version.Get("nodeB") != 1 {
		t.Errorf("expected merged vector clock {nodeA:1, nodeB:1}, got %s", recB.Version.String())
	}
}

func TestReuploadAfterDelete(t *testing.T) {
	store := NewStore()
	store.SetNodeID("node1")

	if err := store.RecordPlacement(Manifest{Namespace: "b", FileID: "k", Size: 10, ChunkIDs: []string{"c1"}}); err != nil {
		t.Fatal(err)
	}
	if !store.DeleteScoped("b", "k") {
		t.Fatal("expected delete to succeed")
	}
	if _, ok := store.LookupScoped("b", "k"); ok {
		t.Fatal("expected key to be hidden after delete")
	}

	if err := store.RecordPlacement(Manifest{Namespace: "b", FileID: "k", Size: 20, ChunkIDs: []string{"c2"}}); err != nil {
		t.Fatal(err)
	}
	got, ok := store.LookupScoped("b", "k")
	if !ok {
		t.Fatal("expected re-uploaded key to be found")
	}
	if got.Size != 20 || len(got.ChunkIDs) != 1 || got.ChunkIDs[0] != "c2" {
		t.Fatalf("unexpected re-uploaded manifest: %+v", got)
	}
}

func TestApplyReplicaDoesNotIncrementAndRespectsTombstone(t *testing.T) {
	storeA := NewStore()
	storeA.SetNodeID("nodeA")
	storeB := NewStore()
	storeB.SetNodeID("nodeB")

	if err := storeA.RecordPlacement(Manifest{Namespace: "b", FileID: "k", Size: 10, ChunkIDs: []string{"c1"}}); err != nil {
		t.Fatal(err)
	}
	m1, _ := storeA.LookupScoped("b", "k")

	// ApplyReplica on storeB must not increment nodeB's clock.
	if err := storeB.ApplyReplica(m1); err != nil {
		t.Fatal(err)
	}
	gotB, ok := storeB.LookupScoped("b", "k")
	if !ok || gotB.Version.Get("nodeB") != 0 || gotB.Version.Get("nodeA") != 1 {
		t.Fatalf("unexpected clock after ApplyReplica: %v (ok=%v)", gotB.Version, ok)
	}

	// Delete on storeA -> tombstone should hide key on storeB and reject stale m1 replay.
	if !storeA.DeleteScoped("b", "k") {
		t.Fatal("delete failed")
	}
	tombstone := storeA.GetAllManifests()[ScopedKey("b", "k")]
	if err := storeB.ApplyReplica(tombstone); err != nil {
		t.Fatal(err)
	}
	if _, ok := storeB.LookupScoped("b", "k"); ok {
		t.Fatal("expected tombstone to hide key on storeB")
	}
	if err := storeB.ApplyReplica(m1); err != nil {
		t.Fatal(err)
	}
	if _, ok := storeB.LookupScoped("b", "k"); ok {
		t.Fatal("stale live replica must not resurrect deleted key")
	}
}

func TestDeleteBucketAfterObjectDelete(t *testing.T) {
	store := NewStore()
	if err := store.CreateBucket("tmp-bucket"); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordPlacement(Manifest{Namespace: "tmp-bucket", FileID: "f1", Size: 5, ChunkIDs: []string{"c1"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteBucket("tmp-bucket"); err == nil {
		t.Fatal("expected DeleteBucket to fail while object is live")
	}
	if !store.DeleteScoped("tmp-bucket", "f1") {
		t.Fatal("expected DeleteScoped to succeed")
	}
	if err := store.DeleteBucket("tmp-bucket"); err != nil {
		t.Fatalf("expected DeleteBucket to succeed after object delete, got: %v", err)
	}
	if store.BucketExists("tmp-bucket") {
		t.Fatal("expected deleted bucket not to exist")
	}
}

func TestPurgeTombstones(t *testing.T) {
	store := NewStore()
	_ = store.RecordPlacement(Manifest{Namespace: "b", FileID: "old", Size: 5, ChunkIDs: []string{"c1"}})
	_ = store.DeleteScoped("b", "old")

	// Backdate DeletedAt to simulate an expired tombstone.
	store.mu.Lock()
	k := ScopedKey("b", "old")
	m := store.manifests[k]
	m.DeletedAt -= 100
	store.manifests[k] = m
	store.mu.Unlock()

	if purged := store.PurgeTombstones(50 * 1e9); purged != 1 {
		t.Fatalf("expected 1 purged tombstone, got %d", purged)
	}
	if _, exists := store.GetAllManifests()[k]; exists {
		t.Fatal("expected purged tombstone to be removed from manifests")
	}
}
