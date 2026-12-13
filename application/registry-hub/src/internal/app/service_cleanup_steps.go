package app

import (
	"context"
	"encoding/json"
	"errors"
	"registry-hub/internal/download"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"time"
)

func (s *Service) acquireDownloadCleanup(ctx context.Context, identity, _ string) (context.Context, func(), bool, error) {
	leaseCtx, objectLease, release, err := s.acquireBackgroundUnitLease(ctx, "download_cleanup", s.tasks.Leases(), "objects/"+identity, "download-cleanup-"+requestID(), objectLeaseTTL)
	if errors.Is(err, lease.ErrHeld) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	guarded := download.WithCleanupGuard(leaseCtx, func(ctx context.Context) error { return s.tasks.Leases().Validate(ctx, objectLease) })
	return guarded, func() { _ = release() }, true, nil
}

func (s *Service) runDownloadQuotaCleanup(ctx context.Context) {
	last := ""
	s.runPeriodicMaintenance(ctx, "download_quota", func(ctx context.Context) (maintenanceProgress, error) {
		before := last
		err := s.downloadManager().CleanupOrphanReservationStep(ctx, &last, s.acquireDownloadCleanup)
		return maintenanceProgress{EntityProgress: last != before, RoundComplete: last == ""}, err
	}, &last)
}

func (s *Service) runStorageOrphanCleanup(ctx context.Context) {
	cleaner, ok := s.store.(interface {
		CleanupOrphansStep(context.Context, time.Duration, string) (string, int, error)
	})
	if !ok {
		return
	}
	token := ""
	s.runPeriodicMaintenance(ctx, "storage_orphans", func(ctx context.Context) (maintenanceProgress, error) {
		next, removed, err := cleaner.CleanupOrphansStep(ctx, time.Hour, token)
		progress := next != token || removed > 0
		if err == nil {
			token = next
		}
		return maintenanceProgress{EntityProgress: progress, RoundComplete: next == ""}, err
	}, &token)
}

type maintenanceProgress struct {
	EntityProgress bool
	RoundComplete  bool
	NextScanAt     time.Time
}

func (s *Service) runPeriodicMaintenance(ctx context.Context, kind string, step func(context.Context) (maintenanceProgress, error), cursor ...any) {
	for ctx.Err() == nil {
		leaderCtx, holder, release, err := s.acquireBackgroundLeaseWithRenewal(ctx, kind, lease.NewManager(s.store), "background/maintenance/"+kind, s.instanceID+"/"+requestID(), sourceSweepLeaseTTL, sourceSweepLeaseRenewal)
		if err == nil {
			s.runMaintenanceLeader(leaderCtx, holder, kind, step, cursor...)
			_ = release()
		} else if !errors.Is(err, lease.ErrHeld) && !errors.Is(err, errBackgroundAdmissionYield) {
			s.backgroundEvent(kind, "lease_failed", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (s *Service) runMaintenanceLeader(ctx context.Context, holder lease.Lease, kind string, step func(context.Context) (maintenanceProgress, error), cursor ...any) {
	interval := 5 * time.Second
	pacedStorageInventory := kind == "storage_inventory" && s.cfg.State.Backend == "postgres"
	if pacedStorageInventory {
		interval = 10 * time.Second
	} else if kind == "storage_inventory" {
		interval = 250 * time.Millisecond
	}
	var pollTicks <-chan time.Time
	if !scheduledCleanupKind(kind) && !pacedStorageInventory {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		pollTicks = ticker.C
	}
	state := maintenanceCheckpoint{Status: backgroundScanStatus{StartedAt: time.Now().UTC(), RunID: requestID()}, Delay: time.Second}
	initial, initialCancel, admitted := s.beginSweepInitialization(ctx, kind)
	if !admitted {
		return
	}
	prior, _, readErr := inventory.Read[maintenanceCheckpoint](initial, s.store, maintenanceCheckpointKey(kind))
	initialCancel()
	if readErr == nil {
		state = prior
		if len(cursor) > 0 && json.Unmarshal(state.Cursor, cursor[0]) != nil {
			s.backgroundEvent(kind, "checkpoint_corrupt", storage.ErrCorruptObject)
			return
		}
	} else if !errors.Is(readErr, storage.ErrNotFound) {
		s.backgroundEvent(kind, "checkpoint_read_failed", readErr)
		return
	}
	state.Delay = max(state.Delay, time.Second)
	if kind == "storage_inventory" {
		initial, cancel := context.WithTimeout(ctx, 5*time.Second)
		collection, _, err := inventory.Read[storageCollection](initial, s.store, storageInventoryPrefix+"checkpoint.json")
		cancel()
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			s.backgroundEvent(kind, "checkpoint_read_failed", err)
			return
		}
		if collection.NextScanAt.After(state.Next) {
			state.Next = collection.NextScanAt
		}
	}
	status := &state.Status
	status.Owner, status.Fence, status.Resumability = holder.Owner, holder.FencingToken, "full_rescan_on_restart"
	if kind == "storage_inventory" || len(cursor) > 0 {
		status.Resumability = "durable_checkpoint"
	}
	nextTurn := time.Now().Add(interval)
	for ctx.Err() == nil {
		if state.Next.After(nextTurn) {
			nextTurn = state.Next
		}
		if s.waitForQueueTurn(ctx, kind, nextTurn, pollTicks, false) == cleanupStopped {
			return
		}
		nextTurn = time.Now().Add(interval)
		if time.Now().Before(state.Next) {
			continue
		}
		bounded, release, ok := s.beginBackgroundUnit(ctx, kind, 15*time.Second)
		if ok {
			previous := *status
			status.LastHeartbeatAt = time.Now().UTC()
			progress, err := step(bounded)
			if pacedStorageInventory {
				nextTurn = time.Now().Add(interval)
			}
			if err != nil {
				s.backgroundEvent(kind, "deferred", err)
				state.Next = time.Now().Add(state.Delay + time.Duration(time.Now().UnixNano()%int64(state.Delay/4+1)))
				state.Delay = min(state.Delay*2, 5*time.Minute)
				status.ErrorAt, status.ErrorClass, status.ErrorRecovered, status.Complete, status.NextAttemptAt = time.Now().UTC(), diagnosticReason(err), false, false, state.Next
				s.recordScanFailure(bounded, kind, "maintenance", status, &state.DiagnosticOutbox, err, 0)
			} else {
				state.Delay = time.Second
				state.Next = progress.NextScanAt
				if !progress.EntityProgress {
					idleNext := time.Now().Add(idleCheckpointInterval)
					if idleNext.After(state.Next) {
						state.Next = idleNext
					}
				}
				status.NextAttemptAt = time.Time{}
				if progress.EntityProgress {
					status.ProgressAt = time.Now().UTC()
					status.LastEntityProgressAt = status.ProgressAt
					status.Processed++
				}
				if progress.EntityProgress {
					status.Complete = false
				}
				if progress.RoundComplete {
					s.metrics.recordBackgroundScanRound(kind, true)
					recordScanRecovery(kind, "maintenance", status, &state.DiagnosticOutbox, "")
					status.Complete = true
					status.ObservedAt = time.Now().UTC()
					status.LastScanCompletedAt = status.ObservedAt
					status.LastSuccessAt = status.ObservedAt
					status.ErrorRecovered = !status.ErrorAt.IsZero()
				}
			}
			status.NextScanAt = time.Now().Add(interval)
			if state.Next.After(status.NextScanAt) {
				status.NextScanAt = state.Next
			}
			if err == nil && !progress.EntityProgress && (!progress.RoundComplete ||
				previous.Complete && time.Since(previous.CheckpointAt) < idleCheckpointInterval) {
				release()
				continue
			}
			checkpointCtx, checkpointCancel := s.backgroundCheckpoint(ctx, kind)
			status.CheckpointAt = time.Now().UTC()
			var checkpointErr error
			if len(cursor) > 0 {
				state.Cursor, checkpointErr = json.Marshal(cursor[0])
			}
			if checkpointErr == nil {
				checkpointErr = s.saveMaintenanceCheckpoint(checkpointCtx, holder, kind, state)
			}
			checkpointCancel()
			release()
			if checkpointErr != nil {
				s.backgroundEvent(kind, "checkpoint_failed", checkpointErr)
				return
			}
		}
	}
}
