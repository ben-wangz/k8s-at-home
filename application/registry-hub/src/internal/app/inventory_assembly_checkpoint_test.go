package app

import (
	"context"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"testing"
	"time"
)

func TestInventoryAssemblyCoalescesOuterCheckpoint(t *testing.T) {
	s, store, leader, state := seedInventoryAssembly(t)
	verifyInventoryAssembly(t, s, store, leader, &state, false, nil)
}

func TestInventoryAssemblyShortBatchRetainsCheckpointCadence(t *testing.T) {
	s, store, leader, state := seedInventoryAssembly(t)
	verifyInventoryAssembly(t, s, store, leader, &state, true, nil)
}

func verifyInventoryAssembly(t *testing.T, s *Service, store *assemblyCheckpointStore, leader lease.Lease, state *inventoryCheckpoint, short bool, reportStatements func()) {
	t.Helper()
	if short {
		s.cfg.Inventory.BatchTimeout = 2 * time.Second
		store.beforeAssemblyRead = func(context.Context) error {
			time.Sleep(time.Millisecond)
			return nil
		}
	}
	ctx := inventory.WithWriteGuard(t.Context(), func(ctx context.Context) error {
		return s.tasks.Leases().Validate(ctx, leader)
	})
	finishInventoryAssembly(t, ctx, s, leader, state)
	t.Logf("%d images, timeout=%s: outer checkpoint reads=%d writes=%d deletes=%d, assembly reads=%d writes=%d deletes=%d", inventoryAssemblyImages,
		s.cfg.Inventory.BatchTimeout, store.checkpointReads, store.checkpointWrites, store.checkpointDeletes, store.assemblyReads, store.assemblyWrites, store.assemblyDeletes)
	if reportStatements != nil {
		reportStatements()
	}
	if store.publicationCheckpoint != 5 {
		t.Fatalf("checkpoint phase at publication = %d, want 5", store.publicationCheckpoint)
	}
	if short {
		if store.assemblyReads != 100 || store.assemblyWrites != 50 || store.checkpointReads != 51 || store.checkpointWrites != 51 {
			t.Fatal("2s batches did not preserve the released assembly grain and checkpoint cadence")
		}
		return
	}
	if store.assemblyWrites < 20 || 2*max(store.checkpointReads, store.checkpointWrites) > store.assemblyWrites {
		t.Fatalf("outer checkpoint reads=%d writes=%d, want at most half of assembly writes=%d", store.checkpointReads, store.checkpointWrites, store.assemblyWrites)
	}
}
