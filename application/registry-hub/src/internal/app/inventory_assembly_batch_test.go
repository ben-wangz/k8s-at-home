package app

import (
	"context"
	"errors"
	"fmt"
	"registry-hub/internal/diagnostics"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"testing"
	"testing/synctest"
	"time"
)

func TestInventoryAssemblyHonorsBatchSize(t *testing.T) {
	for _, tc := range []struct{ size, checkpoints int }{{1, 1}, {2, 1}, {3, 1}, {5, 1}} {
		t.Run(fmt.Sprint(tc.size), func(t *testing.T) {
			s, store, leader, state := seedInventoryAssembly(t)
			s.cfg.Inventory.BatchSize = tc.size
			revision := warmInventoryAssembly(t, s, store, &state)
			if err := s.runInventoryBatch(t.Context(), leader, &state); err != nil {
				t.Fatal(err)
			}
			assertInventoryAssemblyProgress(t, store, tc.size, tc.size, tc.checkpoints, revision, &state)
		})
	}
}

func TestInventoryAssemblyReservesMeasuredCheckpointTime(t *testing.T) {
	for _, tc := range []struct {
		checkpointTime time.Duration
		elapsed        time.Duration
		steps          int
		checkpoints    int
	}{
		{4200 * time.Millisecond, 4700 * time.Millisecond, 1, 1},
		{1800 * time.Millisecond, 4300 * time.Millisecond, 5, 1},
	} {
		t.Run(tc.checkpointTime.String(), func(t *testing.T) {
			s, store, leader, state := seedInventoryAssembly(t)
			s.cfg.Inventory.BatchTimeout = 6 * time.Second
			revision := warmInventoryAssembly(t, s, store, &state)
			synctest.Test(t, func(t *testing.T) {
				guarded := inventory.WithWriteGuard(t.Context(), func(ctx context.Context) error {
					return s.tasks.Leases().Validate(ctx, leader)
				})
				ctx, cancel := context.WithTimeoutCause(guarded, s.cfg.Inventory.BatchTimeout, errInventoryBatchDeadline)
				defer cancel()
				store.beforeAssemblyRead = func(ctx context.Context) error {
					return waitForAssemblyTestStorage(ctx, 500*time.Millisecond)
				}
				store.beforeCheckpointWrite = func(ctx context.Context) error {
					return waitForAssemblyTestStorage(ctx, tc.checkpointTime)
				}
				start := time.Now()
				if err := s.runInventoryBatch(ctx, leader, &state); err != nil || ctx.Err() != nil {
					t.Fatalf("batch did not checkpoint and yield: err=%v ctx=%v", err, ctx.Err())
				}
				if elapsed := time.Since(start); elapsed != tc.elapsed {
					t.Fatalf("elapsed=%s, want %s", elapsed, tc.elapsed)
				}
			})
			assertInventoryAssemblyProgress(t, store, tc.steps, tc.steps, tc.checkpoints, revision, &state)
		})
	}
}

func TestInventoryAssemblyYieldsThroughProductionObserver(t *testing.T) {
	for _, slowStep := range []int{1, 4} {
		t.Run(fmt.Sprint(slowStep), func(t *testing.T) {
			s, store, leader, state := seedInventoryAssembly(t)
			s.cfg.Inventory.BatchTimeout = 6 * time.Second
			revision := warmInventoryAssembly(t, s, store, &state)
			s.store.(*observedStore).diagnosticFailure = s.recordDiagnosticStorageFailure
			s.diagnosticEvents = make(chan diagnostics.Event, 1)
			synctest.Test(t, func(t *testing.T) {
				s.ctx = t.Context()
				guarded := inventory.WithWriteGuard(t.Context(), func(ctx context.Context) error {
					return s.tasks.Leases().Validate(ctx, leader)
				})
				ctx, cancel := context.WithTimeout(guarded, s.cfg.Inventory.BatchTimeout)
				defer cancel()
				batchDeadline, _ := ctx.Deadline()
				store.beforeAssemblyRead = func(ctx context.Context) error {
					if deadline, _ := ctx.Deadline(); deadline != batchDeadline {
						t.Errorf("assembly read deadline = %s, want batch deadline %s", deadline, batchDeadline)
					}
					delay := 600 * time.Millisecond
					if store.assemblyReads == slowStep {
						delay = 2800 * time.Millisecond
						if slowStep == 1 {
							delay = 4500 * time.Millisecond
						}
					}
					if err := waitForAssemblyTestStorage(ctx, delay); err != nil {
						return errors.Join(storage.ErrTimeout, err)
					}
					return nil
				}
				store.beforeCheckpointWrite = func(ctx context.Context) error {
					return waitForAssemblyTestStorage(ctx, 50*time.Millisecond)
				}
				if err := s.runInventoryBatch(ctx, leader, &state); err != nil || ctx.Err() != nil {
					t.Fatalf("slow storage did not yield cleanly: err=%v ctx=%v", err, ctx.Err())
				}
			})
			if store.diagnosticWrites != 0 || s.diagnosticEventsDropped.Load() != 0 {
				t.Fatal("budget yield attempted a diagnostic write")
			}
			assertInventoryAssemblyProgress(t, store, slowStep, slowStep, 1, revision, &state)
		})
	}
}

func TestInventoryAssemblyRealErrorsThroughProductionObserver(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fault      error
		want       error
		cancel     bool
		checkpoint bool
	}{
		{name: "storage timeout", fault: storage.ErrTimeout, want: storage.ErrTimeout},
		{name: "write precondition", fault: storage.ErrConditionFailed, checkpoint: true},
		{name: "parent canceled", want: context.Canceled, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, store, leader, state := seedInventoryAssembly(t)
			revision := warmInventoryAssembly(t, s, store, &state)
			if tc.checkpoint {
				s.cfg.Inventory.BatchSize = 2
			}
			s.store.(*observedStore).diagnosticFailure = s.recordDiagnosticStorageFailure
			s.ctx = t.Context()
			s.diagnosticEvents = make(chan diagnostics.Event, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			store.beforeAssemblyWrite = func(ctx context.Context) error {
				if store.assemblyWrites != 1 {
					return nil
				}
				if tc.cancel {
					cancel()
					return ctx.Err()
				}
				return tc.fault
			}
			if err := s.runInventoryBatch(ctx, leader, &state); !errors.Is(err, tc.want) {
				t.Fatalf("batch error=%v, want %v", err, tc.want)
			}
			if (store.diagnosticWrites > 0) != (tc.fault == storage.ErrTimeout) {
				t.Fatalf("unexpected diagnostic write count: %d", store.diagnosticWrites)
			}
			if tc.checkpoint {
				if store.checkpointWrites != 2 || state.Build != nil || state.BuildPhase != 0 || state.Scan.Complete {
					t.Fatal("a definite write precondition failure did not preserve build restart behavior")
				}
				return
			}
			if store.checkpointWrites != 1 || readInventoryAssemblyRevision(t, store) != revision+1 {
				t.Fatal("failed assembly step committed outer progress")
			}
		})
	}
}

func TestInventoryAssemblyProbesBeforeYieldAtStorageBudget(t *testing.T) {
	s, store, leader, state := seedInventoryAssembly(t)
	ctx, budget := inventoryBudgetContext(t.Context())
	budget.operations.Store(uint64(s.inventoryConfig().BatchSize*8 - 1))
	if err := s.runInventoryBatch(ctx, leader, &state); err != nil {
		t.Fatal(err)
	}
	if state.Batch.Steps != 1 || store.assemblyWrites != 2 || store.checkpointWrites != 1 {
		t.Fatalf("budget yield: batch steps=%d, assembly writes=%d, outer checkpoint writes=%d", state.Batch.Steps, store.assemblyWrites, store.checkpointWrites)
	}
}

func waitForAssemblyTestStorage(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func warmInventoryAssembly(t *testing.T, s *Service, store *assemblyCheckpointStore, state *inventoryCheckpoint) uint64 {
	t.Helper()
	writer := s.inventory.ResumeWriter(*state.Build)
	if done, err := writer.AssembleStep(t.Context(), s.inventoryConfig().BatchSize); err != nil || done {
		t.Fatalf("cannot prewarm assembly: done=%t err=%v", done, err)
	}
	revision := readInventoryAssemblyRevision(t, store)
	store.assemblyReads, store.assemblyWrites = 0, 0
	return revision
}

func readInventoryAssemblyRevision(t *testing.T, store *assemblyCheckpointStore) uint64 {
	t.Helper()
	assembly, _, err := inventory.Read[struct{ Revision uint64 }](t.Context(), store.Store, store.assemblyKey)
	if err != nil {
		t.Fatal(err)
	}
	return assembly.Revision
}

func assertInventoryAssemblyProgress(t *testing.T, store *assemblyCheckpointStore, attempted, completed, checkpoints int, initialRevision uint64, state *inventoryCheckpoint) {
	t.Helper()
	checkpoint, _, err := inventory.Read[inventoryCheckpoint](t.Context(), store.Store, inventory.Prefix+"checkpoint.json")
	if err != nil {
		t.Fatal(err)
	}
	revision := readInventoryAssemblyRevision(t, store) - initialRevision
	t.Logf("assembly reads=%d successful revisions=%d checkpoint writes=%d durable steps=%d in-memory batch steps=%d diagnostic writes=%d", store.assemblyReads, revision, store.checkpointWrites, checkpoint.Steps, state.Batch.Steps, store.diagnosticWrites)
	if store.assemblyReads != attempted || store.assemblyWrites != completed || store.checkpointWrites != checkpoints || revision != uint64(completed) || state.Steps != revision || state.Batch.Steps != revision || checkpoint.Steps != 1 || checkpoint.Batch.Steps != 1 || checkpoint.BuildPhase != 4 {
		t.Fatalf("unexpected assembly progress: writes=%d phase=%d; want reads=%d successful revisions=%d checkpoints=%d", store.assemblyWrites, checkpoint.BuildPhase, attempted, completed, checkpoints)
	}
}
