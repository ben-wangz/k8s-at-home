package app

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"registry-hub/internal/artifact"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
	"registry-hub/internal/storage/filesystem"
	"registry-hub/internal/storage/splitstore"
	"registry-hub/internal/tasks"
)

func TestStateUnknownBlobResultRetainsProtectionUntilReadbackAndAnchor(t *testing.T) {
	ctx := t.Context()
	state, err := dbstate.Open(ctx, "sqlite", filepath.Join(t.TempDir(), "state.db"), 4)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := filesystem.New(t.TempDir())
	if err != nil {
		_ = state.Close()
		t.Fatal(err)
	}
	store := splitstore.New(state, payload)
	t.Cleanup(func() { _ = store.Close() })
	f := newStagedAcceptanceFixtureWithStore(t, 1<<20, store)
	blob := f.cacheObject([]byte("state result response lost after committing the intent and count"), "application/octet-stream")
	descriptor := f.cacheManifest(artifact.Manifest{SchemaVersion: 2, MediaType: ociManifestMediaType, Config: &blob, Layers: []artifact.Descriptor{}})
	root := f.root("state-unknown-result", descriptor)
	var yielded *tasks.Yield
	if err := f.step(root.ID); !errors.As(err, &yielded) || yielded.Status != tasks.WaitingDeps {
		t.Fatalf("prepare root = %v", err)
	}
	intent, err := f.service.records.GetBlobIntentByIdentity(ctx, tasks.BlobIdentity{Authority: root.Authority, Repository: root.Repository, Digest: blob.Digest})
	if err != nil {
		t.Fatal(err)
	}
	fault := &blobResultFailureStore{Store: store, failure: storage.ErrUnknownCommit, commit: true}
	f.service.records = tasks.NewRecords(fault)
	if err := f.step(intent.ID); !errors.Is(err, storage.ErrUnavailable) || !fault.triggered {
		t.Fatalf("uncertain state write and unavailable readback = %v (injected: %v)", err, fault.triggered)
	}
	persisted, err := tasks.NewRecords(store).GetBlobIntent(ctx, intent.ID)
	if err != nil || persisted.State != tasks.IntentVerified {
		t.Fatalf("committed state = %s (%v)", persisted.State, err)
	}
	gate := f.service.gate.State()
	if gate.ProtectionSessionCount != 1 || gate.ReservedDistributionBytes == 0 || gate.ProtectedCacheBytes != blob.Size || len(f.service.solidificationSlots) != 0 {
		t.Fatalf("uncertain state result changed protection or worker accounting: %#v", gate)
	}
	if err := f.service.gate.BeginDrain(ctx); !errors.Is(err, ErrGCProtected) {
		t.Fatalf("GC after uncertain state write = %v", err)
	}
	if removed, err := f.service.cache.Cleanup(ctx, time.Now().Add(time.Minute), 100); err != nil || removed != 0 {
		t.Fatalf("cleanup after uncertain state write = %d, %v", removed, err)
	}
	f.service.records = tasks.NewRecords(store)
	f.transfer(blob)
	if err := f.step(root.ID); err != nil {
		t.Fatalf("anchor after state readback recovery: %v", err)
	}
	if gate := f.service.gate.State(); gate.ProtectionSessionCount != 0 || gate.ReservedDistributionBytes != 0 || gate.ProtectedCacheBytes != 0 {
		t.Fatalf("anchored recovery retained quota: %#v", gate)
	}
	f.mu.Lock()
	uploads := f.uploads[blob.Digest]
	f.mu.Unlock()
	if uploads != 1 {
		t.Fatalf("Distribution uploads across recovery = %d, want 1", uploads)
	}
}
