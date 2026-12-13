package app

import (
	"context"
	"maps"
	"registry-hub/internal/inventory"
	"testing"
	"testing/synctest"
	"time"
)

func TestInventoryAssemblyYieldsAfterSlowDurableStep(t *testing.T) {
	s, store, leader, state := seedInventoryAssembly(t)
	s.cfg.Inventory.BatchTimeout = 4 * time.Second
	revision := warmInventoryAssembly(t, s, store, &state)
	synctest.Test(t, func(t *testing.T) {
		guarded := inventory.WithWriteGuard(t.Context(), func(ctx context.Context) error {
			return s.tasks.Leases().Validate(ctx, leader)
		})
		ctx, cancel := context.WithTimeoutCause(guarded, s.cfg.Inventory.BatchTimeout, errInventoryBatchDeadline)
		defer cancel()
		store.beforeAssemblyRead = func(ctx context.Context) error {
			delay := 400 * time.Millisecond
			if store.assemblyReads == 4 {
				delay = 1600 * time.Millisecond
			}
			return waitForAssemblyTestStorage(ctx, delay)
		}
		store.beforeCheckpointWrite = func(ctx context.Context) error {
			return waitForAssemblyTestStorage(ctx, 700*time.Millisecond)
		}
		started := time.Now()
		if err := s.runInventoryBatch(ctx, leader, &state); err != nil || ctx.Err() != nil {
			t.Fatalf("batch failed after durable assembly progress: batch=%v ctx=%v", err, ctx.Err())
		}
		if elapsed := time.Since(started); elapsed != 3500*time.Millisecond {
			t.Fatalf("batch yielded after %s, want 3.5s", elapsed)
		}
	})
	assertInventoryAssemblyProgress(t, store, 4, 4, 1, revision, &state)
	store.beforeAssemblyRead, store.beforeCheckpointWrite = nil, nil
	next := takeOverInventoryAssembly(t, s, leader, &state, 1)
	if resumed := readInventoryAssemblyRevision(t, store); resumed != revision+4 {
		t.Fatalf("takeover changed assembly revision to %d, want %d", resumed, revision+4)
	}
	guarded := inventory.WithWriteGuard(t.Context(), func(ctx context.Context) error {
		return s.tasks.Leases().Validate(ctx, next)
	})
	finishInventoryAssembly(t, guarded, s, next, &state)
	if store.publicationCheckpoint != 5 {
		t.Fatalf("publication did not observe persisted phase 5: %d", store.publicationCheckpoint)
	}
}

func TestInventoryAssemblyDefersPhaseTransitionUntilNextBatch(t *testing.T) {
	s, store, leader, state := seedInventoryAssembly(t)
	s.cfg.Inventory.BatchTimeout = 6 * time.Second
	writer := s.inventory.ResumeWriter(*state.Build)
	if err := writer.AddImage(t.Context(), inventory.Image{ID: "00-platform", Scope: "platform", Category: "unknown"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	prepareInventoryAssemblyWithPendingImages(t, s, store, &state, 1)
	store.assemblyReads = 0
	synctest.Test(t, func(t *testing.T) {
		guarded := inventory.WithWriteGuard(t.Context(), func(ctx context.Context) error {
			return s.tasks.Leases().Validate(ctx, leader)
		})
		ctx, cancel := context.WithTimeoutCause(guarded, s.cfg.Inventory.BatchTimeout, errInventoryBatchDeadline)
		defer cancel()
		store.beforeCheckpointWrite = func(ctx context.Context) error {
			return waitForAssemblyTestStorage(ctx, 1800*time.Millisecond)
		}
		store.beforeAssemblyRead = func(ctx context.Context) error {
			if store.assemblyReads == 2 {
				return waitForAssemblyTestStorage(ctx, 2600*time.Millisecond)
			}
			return nil
		}
		started := time.Now()
		if err := s.runInventoryBatch(ctx, leader, &state); err != nil || ctx.Err() != nil || time.Since(started) != 4400*time.Millisecond {
			t.Fatalf("phase transition did not defer within budget: elapsed=%s batch=%v ctx=%v", time.Since(started), err, ctx.Err())
		}
	})
	if state.BuildPhase != 4 || store.checkpointWrites != 1 || store.publicationCheckpoint != 0 {
		t.Fatalf("transition was not deferred: phase=%d checkpoints=%d publication phase=%d", state.BuildPhase, store.checkpointWrites, store.publicationCheckpoint)
	}
	store.beforeCheckpointWrite, store.beforeAssemblyRead = nil, nil
	ctx := t.Context()
	assembly, version, err := inventory.Read[struct {
		inventory.Snapshot
		Phase int
	}](ctx, store.Store, store.assemblyKey)
	if err != nil || assembly.Phase != 2 || assembly.UniqueManifests != 1 || assembly.Pages["reference"] != 1 || assembly.Counts["reference:unknown"] != inventoryAssemblyImages {
		t.Fatalf("completed assembly did not retain counts and pages: %+v err=%v", assembly, err)
	}
	next := takeOverInventoryAssembly(t, s, leader, &state, 1)
	guarded := inventory.WithWriteGuard(ctx, func(ctx context.Context) error {
		return s.tasks.Leases().Validate(ctx, next)
	})
	finishInventoryAssembly(t, guarded, s, next, &state)
	published, _, err := inventory.Read[inventory.Snapshot](ctx, store.Store, inventory.Prefix+"current.json")
	if err != nil || published.BuilderFence != next.FencingToken || published.UniqueManifests != assembly.UniqueManifests || !maps.Equal(published.Pages, assembly.Pages) || !maps.Equal(published.Counts, assembly.Counts) || store.publicationCheckpoint != 5 {
		t.Fatalf("publication did not reconstruct the fenced snapshot: %+v phase=%d assembly version=%q err=%v", published, store.publicationCheckpoint, version, err)
	}
}
