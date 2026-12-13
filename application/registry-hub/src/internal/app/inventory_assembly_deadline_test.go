package app

import (
	"context"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"testing"
	"testing/synctest"
	"time"
)

func TestInventoryAssemblyBatchDeadlineAfterCheckpoint(t *testing.T) {
	for _, tt := range []struct {
		name       string
		stopParent bool
		want       error
	}{
		{name: "batch deadline"},
		{name: "parent canceled", stopParent: true, want: context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, store, leader, state := seedInventoryAssembly(t)
			s.cfg.Inventory.BatchTimeout = 6 * time.Second
			revision := warmInventoryAssembly(t, s, store, &state)
			synctest.Test(t, func(t *testing.T) {
				parent, stop := context.WithCancel(t.Context())
				defer stop()
				ctx, cancel := context.WithTimeoutCause(parent, s.cfg.Inventory.BatchTimeout, errInventoryBatchDeadline)
				defer cancel()
				store.afterCheckpointWrite = func(ctx context.Context) {
					if tt.stopParent {
						stop()
					}
					<-ctx.Done()
				}
				if err := s.runInventoryBatch(ctx, leader, &state); !errors.Is(err, tt.want) {
					t.Errorf("batch stopped after a successful checkpoint: got %v, want %v", err, tt.want)
				}
			})
			assertInventoryAssemblyProgress(t, store, 1, 1, 1, revision, &state)
		})
	}
}

func TestInventoryAssemblyBatchDeadlineWhileCheckpointing(t *testing.T) {
	s, store, leader, state := seedInventoryAssembly(t)
	s.cfg.Inventory.BatchTimeout = 6 * time.Second
	revision := warmInventoryAssembly(t, s, store, &state)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeoutCause(t.Context(), s.cfg.Inventory.BatchTimeout, errInventoryBatchDeadline)
		defer cancel()
		store.beforeCheckpointWrite = func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}
		if err := s.runInventoryBatch(ctx, leader, &state); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unfinished checkpoint returned %v, want deadline exceeded", err)
		}
	})
	if store.checkpointWrites != 0 || readInventoryAssemblyRevision(t, store) != revision+1 {
		t.Fatal("expected assembly progress without an outer checkpoint")
	}
}

func TestInventoryAssemblyUsesBatchDeadlineForCommitReadback(t *testing.T) {
	for _, expires := range []bool{false, true} {
		name := "confirmed"
		if expires {
			name = "batch deadline"
		}
		t.Run(name, func(t *testing.T) {
			s, store, leader, state := seedInventoryAssembly(t)
			s.cfg.Inventory.BatchTimeout = 6 * time.Second
			s.cfg.Inventory.BatchSize = 2
			revision := warmInventoryAssembly(t, s, store, &state)
			synctest.Test(t, func(t *testing.T) {
				guarded := inventory.WithWriteGuard(t.Context(), func(ctx context.Context) error {
					return s.tasks.Leases().Validate(ctx, leader)
				})
				ctx, cancel := context.WithTimeout(guarded, s.cfg.Inventory.BatchTimeout)
				defer cancel()
				deadline, _ := ctx.Deadline()
				store.afterAssemblyWrite = func(ctx context.Context) error {
					if store.assemblyWrites != 2 {
						return nil
					}
					if expires {
						<-ctx.Done()
						return errors.Join(storage.ErrUnknownCommit, ctx.Err())
					}
					return errors.Join(storage.ErrUnknownCommit, waitForAssemblyTestStorage(ctx, 2200*time.Millisecond))
				}
				store.beforeAssemblyRead = func(readCtx context.Context) error {
					if store.assemblyReads == 3 {
						if got, _ := readCtx.Deadline(); got != deadline {
							t.Errorf("readback deadline = %s, want batch deadline %s", got, deadline)
						}
						return waitForAssemblyTestStorage(readCtx, 240*time.Millisecond)
					}
					return readCtx.Err()
				}
				store.beforeCheckpointWrite = func(ctx context.Context) error {
					return waitForAssemblyTestStorage(ctx, 20*time.Millisecond)
				}
				err := s.runInventoryBatch(ctx, leader, &state)
				if expires {
					if !errors.Is(err, storage.ErrUnknownCommit) || !errors.Is(err, context.DeadlineExceeded) || store.checkpointWrites != 1 {
						t.Fatalf("unconfirmed commit: err=%v, outer writes=%d", err, store.checkpointWrites)
					}
				} else if err != nil || ctx.Err() != nil {
					t.Fatalf("confirmed commit did not complete within the batch: err=%v ctx=%v", err, ctx.Err())
				}
			})
			if expires {
				if got := readInventoryAssemblyRevision(t, store); got != revision+2 {
					t.Fatalf("committed assembly revision = %d, want %d", got, revision+2)
				}
				leader = takeOverInventoryAssembly(t, s, leader, &state, 1)
			} else {
				assertInventoryAssemblyProgress(t, store, 3, 2, 1, revision, &state)
			}
			store.beforeAssemblyRead, store.afterAssemblyWrite, store.beforeCheckpointWrite = nil, nil, nil
			guarded := inventory.WithWriteGuard(t.Context(), func(ctx context.Context) error {
				return s.tasks.Leases().Validate(ctx, leader)
			})
			finishInventoryAssembly(t, guarded, s, leader, &state)
		})
	}
}

func TestInventoryAssemblyResumesAfterOuterCheckpointFailure(t *testing.T) {
	s, store, leader, state := seedInventoryAssembly(t)
	revision := prepareInventoryAssemblyWithPendingImages(t, s, store, &state, 6)
	synctest.Test(t, func(t *testing.T) {
		guarded := inventory.WithWriteGuard(t.Context(), func(ctx context.Context) error {
			return s.tasks.Leases().Validate(ctx, leader)
		})
		ctx, cancel := context.WithTimeout(guarded, s.cfg.Inventory.BatchTimeout)
		defer cancel()
		store.beforeCheckpointWrite = func(ctx context.Context) error {
			if store.checkpointWrites == 1 {
				return storage.ErrTimeout
			}
			return waitForAssemblyTestStorage(ctx, 50*time.Millisecond)
		}
		if err := s.runInventoryBatch(ctx, leader, &state); !errors.Is(err, storage.ErrTimeout) {
			t.Fatalf("phase transition checkpoint failure = %v", err)
		}
	})
	store.beforeCheckpointWrite = nil
	ctx := t.Context()
	assembly, version, err := inventory.Read[struct {
		Revision uint64
		Phase    int
	}](ctx, store, store.assemblyKey)
	if err != nil || assembly.Phase != 2 || assembly.Revision < revision+5 || state.BuildPhase != 5 || store.checkpointWrites != 1 || store.publicationCheckpoint != 0 {
		t.Fatalf("mandatory transition failed after assembly: revision=%d initial=%d phase=%d outer writes=%d publication phase=%d err=%v", assembly.Revision, revision, assembly.Phase, store.checkpointWrites, store.publicationCheckpoint, err)
	}
	t.Logf("failed phase transition retained %d assembly revisions beyond the probe", assembly.Revision-revision-1)
	state = inventoryCheckpoint{}
	next := takeOverInventoryAssembly(t, s, leader, &state, 1)
	if entry, err := store.Head(ctx, store.assemblyKey); err != nil || entry.Version != version {
		t.Fatalf("takeover rewrote durable assembly progress: %v", err)
	}
	guarded := inventory.WithWriteGuard(ctx, func(ctx context.Context) error {
		return s.tasks.Leases().Validate(ctx, next)
	})
	if err := s.advanceInventory(guarded, next, &state); err != nil {
		t.Fatal(err)
	}
	entry, err := store.Head(ctx, store.assemblyKey)
	if err != nil || entry.Version != version || state.BuildPhase != 5 || store.publicationCheckpoint != 0 {
		t.Fatalf("recovered transition rewrote assembly or published early: version=%q phase=%d publication phase=%d err=%v", entry.Version, state.BuildPhase, store.publicationCheckpoint, err)
	}
	finishInventoryAssembly(t, guarded, s, next, &state)
	if store.publicationCheckpoint != 5 {
		t.Fatalf("publication did not observe persisted phase 5: %d", store.publicationCheckpoint)
	}
}
