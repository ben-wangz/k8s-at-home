package app

import (
	"context"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"time"
)

func (s *Service) runSourceScanTurn(ctx context.Context, holder lease.Lease, kind, prefix string, p *sourceSweepCheckpoint, step sourceSweepStep, end sourceSweepEnd, lastSave *time.Time) error {
	unit, release, ok := s.beginSourceSweepUnit(ctx, kind)
	if !ok {
		return nil
	}
	defer func() {
		release()
		s.updateWorker(kind, func(state *workerStatus) {
			state.Resumability, state.LastEntityProgressAt, state.ErrorClass = "durable_checkpoint", p.Status.LastEntityProgressAt, p.Status.ErrorClass
			state.WaitReason, state.DependencyGeneration, state.DependencyCheckedAt = p.Status.WaitReason, p.Status.DependencyGeneration, p.Status.DependencyCheckedAt
			if p.Status.WaitReason != "" {
				state.State = "waiting_dependency"
			}
		})
	}()
	guarded := inventory.WithWriteGuard(unit, func(check context.Context) error {
		return lease.NewManager(s.store).Validate(check, holder)
	})
	if kind == "task_reconciliation" {
		s.reconcileQueuedProtectionWaits(guarded, time.Now())
		if time.Now().Before(p.NextRound) {
			return nil
		}
	}
	if kind == "diagnostic_retention_events" && p.EventRoundEndDate == "" {
		if err := s.initializeDiagnosticEventRound(guarded, prefix, p, time.Now().UTC()); err != nil {
			s.backgroundEvent(kind, "partition_read_failed", err)
			s.failSourceScan(guarded, kind, prefix, p, err)
			return nil
		}
	}
	scanPrefix := prefix
	if kind == "diagnostic_retention_events" && p.EventPartitionDate != "" {
		scanPrefix += p.EventPartitionDate + "/"
	}
	p.Status.LastHeartbeatAt = time.Now().UTC()
	p.Status.Complete = false
	if err := importSourceSweepBackoff(guarded, s, kind, p, 16); err != nil {
		s.failSourceScan(guarded, kind, scanPrefix, p, err)
	}
	if recoveryWriter(kind) && s.recoveryBlocked() {
		s.sourceDependencyWait(guarded, kind, p, errRecoveryPaused)
	} else {
		if p.Status.WaitReason == "protection_recovery" {
			p.Status.WaitReason, p.Status.DependencyGeneration = "", ""
		}
		if kind == "receipt_cleanup_preview" {
			resetReceiptCleanupPreviewCounts(p)
		}
		s.sourceSweepBatch(guarded, kind, scanPrefix, p, step)
	}
	forceSave := s.finishSourceScanTurn(guarded, kind, prefix, p, end)
	p.Status.Processed, p.Status.NextScanAt = p.Cursor.Entities, p.NextRound
	if forceSave || kind == "quota_waiters" || p.Cursor.Entities == 0 || p.Status.WaitReason != "" || time.Since(*lastSave) >= 5*time.Second {
		checkpoint, cancel := s.sourceSweepCheckpointContext(ctx, guarded, kind)
		p.Status.CheckpointAt = time.Now().UTC()
		err := s.saveSourceSweep(checkpoint, holder, kind, *p)
		cancel()
		if err != nil {
			return err
		}
		*lastSave = time.Now()
	}
	return nil
}

func (s *Service) finishSourceScanTurn(ctx context.Context, kind, prefix string, p *sourceSweepCheckpoint, end sourceSweepEnd) bool {
	if !p.Cursor.Done || p.Status.WaitReason != "" || !sourceBudgetAvailable(ctx) {
		return false
	}
	if kind == "diagnostic_retention_events" && p.EventPartitionDate != "none" && p.EventPartitionDate < p.EventRoundEndDate {
		date, err := time.Parse("20060102", p.EventPartitionDate)
		if err != nil {
			s.failSourceScan(ctx, kind, prefix, p, err)
			return false
		}
		p.EventPartitionDate = date.Add(24 * time.Hour).Format("20060102")
		p.Cursor = inventory.Cursor{}
		p.NextRound = time.Now().UTC()
		p.Status.LastCursorProgressAt = p.NextRound
		return true
	}
	if end != nil {
		if err := end(ctx, p); err != nil {
			s.failSourceScan(ctx, kind, prefix, p, err)
			return false
		}
	}
	s.completeSourceRound(kind, p)
	return false
}
