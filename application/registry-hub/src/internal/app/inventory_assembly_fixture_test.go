package app

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
	"testing"
	"time"
)

const inventoryAssemblyImages = 48

type assemblyCheckpointStore struct {
	storage.Store
	assemblyKey                                          string
	assemblyReads, assemblyWrites, assemblyDeletes       int
	checkpointReads, checkpointWrites, checkpointDeletes int
	beforeAssemblyRead                                   func(context.Context) error
	beforeCheckpointWrite, beforeAssemblyWrite           func(context.Context) error
	afterCheckpointWrite                                 func(context.Context)
	afterAssemblyWrite                                   func(context.Context) error
	publicationCheckpoint, diagnosticWrites              int
}

func (s *assemblyCheckpointStore) Get(ctx context.Context, key string) (storage.Object, error) {
	if key == inventory.Prefix+"checkpoint.json" {
		s.checkpointReads++
	}
	if key == s.assemblyKey {
		s.assemblyReads++
		if s.beforeAssemblyRead != nil {
			if err := s.beforeAssemblyRead(ctx); err != nil {
				return storage.Object{}, err
			}
		}
	}
	return s.Store.Get(ctx, key)
}

func (s *assemblyCheckpointStore) Put(ctx context.Context, key string, body io.Reader, size int64, options storage.PutOptions) (storage.Entry, error) {
	if ctx.Value(diagnosticWriteKey{}) != nil {
		s.diagnosticWrites++
	}
	if key == inventory.Prefix+"checkpoint.json" {
		if s.beforeCheckpointWrite != nil {
			if err := s.beforeCheckpointWrite(ctx); err != nil {
				return storage.Entry{}, err
			}
		}
	}
	if key == inventory.Prefix+"current.json" {
		checkpoint, _, err := inventory.Read[inventoryCheckpoint](ctx, s.Store, inventory.Prefix+"checkpoint.json")
		if err != nil {
			return storage.Entry{}, err
		}
		s.publicationCheckpoint = checkpoint.BuildPhase
	}
	if key == s.assemblyKey && s.beforeAssemblyWrite != nil {
		if err := s.beforeAssemblyWrite(ctx); err != nil {
			return storage.Entry{}, err
		}
	}
	entry, err := s.Store.Put(ctx, key, body, size, options)
	if err == nil {
		switch key {
		case inventory.Prefix + "checkpoint.json":
			s.checkpointWrites++
			if s.afterCheckpointWrite != nil {
				s.afterCheckpointWrite(ctx)
			}
		case s.assemblyKey:
			s.assemblyWrites++
			if s.afterAssemblyWrite != nil {
				return entry, s.afterAssemblyWrite(ctx)
			}
		}
	}
	return entry, err
}

func (s *assemblyCheckpointStore) Delete(ctx context.Context, key string) error {
	s.countDelete(key)
	return s.Store.Delete(ctx, key)
}

func (s *assemblyCheckpointStore) DeleteIfMatch(ctx context.Context, key, version string) error {
	s.countDelete(key)
	return s.Store.DeleteIfMatch(ctx, key, version)
}

func (s *assemblyCheckpointStore) countDelete(key string) {
	switch key {
	case inventory.Prefix + "checkpoint.json":
		s.checkpointDeletes++
	case s.assemblyKey:
		s.assemblyDeletes++
	}
}

func seedInventoryAssembly(t *testing.T) (*Service, *assemblyCheckpointStore, lease.Lease, inventoryCheckpoint) {
	t.Helper()
	ctx := t.Context()
	db, err := dbstate.Open(ctx, "sqlite", filepath.Join(t.TempDir(), "state.sqlite"), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return seedInventoryAssemblyWithStore(t, db)
}

func seedInventoryAssemblyWithStore(t *testing.T, db storage.Store) (*Service, *assemblyCheckpointStore, lease.Lease, inventoryCheckpoint) {
	t.Helper()
	ctx := t.Context()
	store := &assemblyCheckpointStore{Store: db}
	f := newStagedAcceptanceFixtureWithStore(t, 1<<20, store)
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.requests != 0 {
			t.Errorf("unexpected Registry requests during local snapshot assembly: %d", f.requests)
		}
	})
	enableInventory(f)
	s := f.service
	s.cfg.Inventory = s.inventoryConfig()
	s.cfg.Inventory.BatchSize = 16
	leader, err := s.tasks.Leases().Acquire(ctx, "inventory/builder", "assembly", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	writer := s.inventory.NewWriter(time.Now().UTC(), time.Hour, leader.FencingToken)
	gate, err := s.inventoryEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	writer.Snapshot.GCEpoch = gate.Epoch
	store.assemblyKey = inventory.Prefix + "snapshots/" + writer.Snapshot.SnapshotID + "/assembly.json"
	for i := range inventoryAssemblyImages {
		image := inventory.Image{ID: fmt.Sprintf("image-%02d", i), Scope: "reference", Category: "unknown"}
		if err := writer.AddImage(ctx, image, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	state := inventoryCheckpoint{SchemaVersion: 2, Fence: leader.FencingToken, Build: &writer.Snapshot, BuildPhase: 4, Scan: inventoryScan{Complete: true}}
	if err := s.inventory.Immutable(ctx, inventory.Prefix+"checkpoint.json", state); err != nil {
		t.Fatal(err)
	}
	store.checkpointWrites = 0
	return s, store, leader, state
}

func finishInventoryAssembly(t *testing.T, ctx context.Context, s *Service, leader lease.Lease, state *inventoryCheckpoint) {
	t.Helper()
	id := state.Build.SnapshotID
	for i := 0; state.Build != nil && i < 100; i++ {
		batchCtx, cancel := context.WithTimeout(ctx, s.inventoryConfig().BatchTimeout)
		err := s.runInventoryBatch(batchCtx, leader, state)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	if state.Build != nil {
		t.Fatal("snapshot build did not finish")
	}
	page, err := s.inventory.Images(ctx, inventory.Query{Kind: "images", Scope: "reference", Limit: inventoryAssemblyImages}, nil, time.Minute)
	if err != nil || page.SnapshotID != id || len(page.Items) != inventoryAssemblyImages {
		t.Fatalf("published snapshot = %s, images = %d, error = %v", page.SnapshotID, len(page.Items), err)
	}
	for i, image := range page.Items {
		if expected := fmt.Sprintf("image-%02d", i); image.ID != expected {
			t.Fatalf("image %d = %s, want %s", i, image.ID, expected)
		}
	}
}
