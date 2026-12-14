package app

import (
	"context"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"time"
)

const inventoryMinimumIdle = 5 * time.Second

// Keep the existing checkpoint cadence for batches with less than one second of reserve.
const inventoryAssemblyMinBatchTimeout = 4 * time.Second

var errInventoryBatchDeadline = errors.New("inventory batch time budget exhausted")

func (s *Service) claimInventory(ctx context.Context, leader lease.Lease, state *inventoryCheckpoint) error {
	if err := s.tasks.Leases().Validate(ctx, leader); err != nil {
		return err
	}
	// Fence the publication pointer before adopting an older build's frozen pages.
	if err := s.fenceInventoryPublication(ctx, leader.FencingToken); err != nil {
		return err
	}
	return s.updateInventoryCheckpoint(ctx, func(current *inventoryCheckpoint) error {
		if current.SchemaVersion < 0 || current.SchemaVersion > 2 {
			return storage.ErrCorruptObject
		}
		if current.Fence > leader.FencingToken {
			return inventory.ErrSuperseded
		}
		current.SchemaVersion, current.Fence = 2, leader.FencingToken
		// A new leader reconciles missed markers before resuming cheap routine refreshes.
		current.NextReconcileAt, current.NextScanAt = time.Time{}, time.Time{}
		if current.Build != nil {
			current.Build.BuilderFence = leader.FencingToken
		}
		*state = *current
		return nil
	})
}

func (s *Service) fenceInventoryPublication(ctx context.Context, fence uint64) error {
	if _, err := s.store.Head(ctx, inventory.Prefix+"current.json"); errors.Is(err, storage.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	return inventory.Update(ctx, s.store, inventory.Prefix+"current.json", func(current *inventory.Snapshot) error {
		if current.BuilderFence > fence {
			return inventory.ErrSuperseded
		}
		if current.SnapshotID != "" {
			current.BuilderFence = fence
		}
		return nil
	})
}

func (s *Service) runInventoryBatch(ctx context.Context, leader lease.Lease, state *inventoryCheckpoint) error {
	ctx, budget := inventoryBudgetContext(ctx)
	cfg := s.inventoryConfig()
	reserve := inventoryCheckpointReserve(cfg.BatchTimeout)
	state.Batch = inventoryBatchProgress{StartedAt: time.Now().UTC()}
	for {
		// At this boundary, expiration of the batch's own budget is a yield.
		if err := ctx.Err(); err != nil && context.Cause(ctx) != errInventoryBatchDeadline {
			return err
		}
		if state.Batch.Steps >= uint64(cfg.BatchSize) || s.inventoryIdle(state) {
			return nil
		}
		needed := reserve
		if state.Build != nil && state.BuildPhase == 4 {
			needed = budget.assemblyCheckpointReserve(cfg.BatchTimeout)
		}
		if budget.exhausted(cfg.BatchSize) || !inventoryHasTime(ctx, needed) {
			if s.metrics != nil {
				s.metrics.recordEvent("inventory_budget_yield")
			}
			return nil
		}
		if err := s.advanceInventory(ctx, leader, state); err != nil {
			return err
		}
	}
}

func (s *Service) recordInventoryProgress(ctx context.Context, leader lease.Lease, state *inventoryCheckpoint, budget *inventoryBudget, assemblyStep bool) error {
	// After the first checkpoint, assembly.json can resume work that stays
	// in phase 4. Every phase transition still requires an outer checkpoint.
	checkpoint := !assemblyStep || state.BuildPhase != 4 || budget.assemblyCheckpointTime == 0
	checkpointStarted := time.Now()
	if checkpoint {
		if err := s.tasks.Leases().Validate(ctx, leader); err != nil {
			return err
		}
	}
	state.ProgressAt = time.Now().UTC()
	state.Steps++
	if budget != nil {
		state.Batch.Steps++
	}
	if checkpoint {
		if budget != nil {
			state.Batch.StorageOperations = budget.operations.Load()
		}
		if err := s.saveInventoryCheckpoint(ctx, state); err != nil {
			return err
		}
		if assemblyStep {
			budget.assemblyCheckpointTime = max(time.Nanosecond, budget.assemblyCheckpointTime, time.Since(checkpointStarted))
		}
	}
	if s.metrics != nil && s.metrics.inventory != nil {
		s.metrics.inventory.progress.Set(float64(state.ProgressAt.Unix()))
		s.metrics.inventory.steps.Set(float64(state.Steps))
	}
	return nil
}

const inventoryCheckpointKey = inventory.Prefix + "checkpoint.json"

func (s *Service) saveInventoryCheckpoint(ctx context.Context, state *inventoryCheckpoint) error {
	return s.updateInventoryCheckpoint(ctx, func(old *inventoryCheckpoint) error {
		if old.Fence > state.Fence {
			return inventory.ErrSuperseded
		}
		*old = *state
		return nil
	})
}

func (s *Service) updateInventoryCheckpoint(ctx context.Context, change func(*inventoryCheckpoint) error) error {
	started := time.Now()
	phase := -1
	ctx = context.WithValue(ctx, inventoryCheckpointPhaseKey{}, &phase)
	err := inventory.Update(ctx, s.store, inventoryCheckpointKey, func(state *inventoryCheckpoint) error {
		err := change(state)
		phase = state.BuildPhase
		return err
	})
	s.metrics.observeInventoryCheckpoint(phase, started, err)
	return err
}

func (s *Service) inventoryIdle(state *inventoryCheckpoint) bool {
	if state.Build != nil || state.Delta != nil || state.FullReconcilePending || state.Scan.Phase != 0 || state.Scan.Token != "" || state.Scan.Page != nil || state.Scan.Root != nil || len(state.Scan.Links) > 0 {
		return false
	}
	if s.inventoryDirty.Load() {
		return state.NextEventScanAt.After(time.Now())
	}
	return state.NextScanAt.After(time.Now())
}

func (s *Service) maintainInventory(ctx context.Context, state *inventoryCheckpoint, pendingPlaceholder string) {
	if state.NextMaintenanceAt.After(time.Now()) {
		return
	}
	state.NextMaintenanceAt = time.Now().Add(30 * time.Second)
	budget := min(5*time.Second, s.inventoryConfig().BatchTimeout/4)
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	ctx = withStorageReason(ctx, "inventory_maintenance")
	var err error
	reserve := budget / 4
	complete := [3]bool{}
	for step := 0; step < s.inventoryConfig().BatchSize; step++ {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < reserve {
			if s.metrics != nil {
				s.metrics.recordEvent("inventory_maintenance_budget_yield")
			}
			break
		}
		started := time.Now()
		phase := state.MaintenancePhase % len(complete)
		if !complete[phase] {
			switch phase {
			case 0:
				complete[phase], err = s.cleanupInventorySnapshots(ctx, "", pendingPlaceholder)
			case 1:
				complete[phase], err = s.cleanupInventoryWork(ctx)
			case 2:
				complete[phase], err = s.cleanupInventoryFragments(ctx)
			}
		}
		state.MaintenancePhase = (phase + 1) % len(complete)
		reserve = max(reserve, 2*time.Since(started))
		if err != nil || complete[0] && complete[1] && complete[2] {
			break
		}
	}
	if err == nil && complete[0] && complete[1] && complete[2] {
		state.NextMaintenanceAt = time.Now().Add(2 * time.Minute)
	}
	if err != nil && !errors.Is(err, storage.ErrConditionFailed) {
		if s.metrics != nil {
			s.metrics.recordEvent("inventory_maintenance_failed")
		}
		if s.logger != nil {
			s.logger.Warn("inventory maintenance deferred", "error", err)
		}
	}
}
