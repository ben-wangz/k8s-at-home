package app

import (
	"context"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"time"
)

func (s *Service) runSourceSweepStateLeader(ctx context.Context, holder lease.Lease, kind, prefix string, step sourceSweepStep, end sourceSweepEnd) {
	p, err := s.loadSourceSweepState(ctx, holder, kind)
	if err != nil {
		if ctx.Err() == nil {
			s.backgroundEvent(kind, "checkpoint_read_failed", err)
		}
		return
	}
	if scheduledCleanupKind(kind) {
		s.runCleanupSourceSweep(ctx, holder, kind, prefix, &p, step, end)
		return
	}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var retryScheduleUpdates chan sourceRetryScheduleUpdate
	if sourceSweepUsesDurableRetry(kind) {
		retryScheduleUpdates = make(chan sourceRetryScheduleUpdate, 1)
		scheduleCtx, scheduleCancel := context.WithCancel(ctx)
		scheduleDone := make(chan struct{})
		go func() {
			defer close(scheduleDone)
			s.watchSourceRetrySchedule(scheduleCtx, kind, retryScheduleUpdates)
		}()
		defer func() {
			scheduleCancel()
			<-scheduleDone
		}()
	}
	var signalCheck time.Time
	var lastSave time.Time
	var retryAt time.Time
	retryDispatch := sourceRetryDispatchState{backoff: time.Second}
	retryStatus := sourceRetryStatusRefreshState{backoff: sourceRetryStatusRefreshInterval}
	retryIndexRepair := sourceRetryIndexRepairState{nextAt: time.Now(), backoff: time.Second}
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-s.backgroundWake[kind]:
			p.IdleRounds = 0
			p.NextRound = advanceScanWake(p.NextRound, p.Status.NextAttemptAt, time.Now())
		case <-ticker.C:
		case update := <-retryScheduleUpdates:
			if update.err != nil {
				s.backgroundEvent(kind, update.stage, update.err)
				retryAt = time.Time{}
				retryDispatch.after = time.Time{}
				retryDispatch.backoff = time.Second
			} else {
				retryAt = update.dueAt
				if retryAt.IsZero() {
					retryDispatch.after = time.Time{}
					retryDispatch.backoff = time.Second
				}
			}
		}
		retryAt = knownSourceRetryAt(retryAt, p.Status.NextRetryAt, time.Now())
		if kind == "quota_waiters" && time.Since(signalCheck) >= 5*time.Second {
			checkCtx, checkCancel := context.WithTimeout(ctx, 2*time.Second)
			err = s.refreshQuotaSignal(checkCtx, &p)
			checkCancel()
			signalCheck = time.Now()
			if err != nil {
				s.backgroundEvent(kind, "signal_read_failed", err)
			}
		}
		if p.Status.WaitReason == "protection_recovery" && !s.recoveryBlocked() {
			p.NextRound = time.Time{}
		}
		scanDue := !time.Now().Before(p.NextRound)
		if sourceSweepUsesDurableRetry(kind) {
			processed, dispatchErr := s.dispatchScheduledSourceRetry(ctx, holder, kind, &p, step, retryAt, scanDue, &retryDispatch)
			if dispatchErr != nil {
				return
			}
			if processed {
				if err := s.refreshSourceRetryStatusIfDue(ctx, holder, kind, &p, &retryStatus); err != nil {
					s.backgroundEvent(kind, "checkpoint_failed", err)
					return
				}
				continue
			}
		}
		protectionWaitDue := kind == "task_reconciliation" && s.protectionTaskWaits.due(time.Now()) && s.canReconcileProtectionWaits()
		if !scanDue && !protectionWaitDue {
			if err := s.refreshSourceRetryStatusIfDue(ctx, holder, kind, &p, &retryStatus); err != nil {
				s.backgroundEvent(kind, "checkpoint_failed", err)
				return
			}
			s.runSourceRetryIndexRepairIfDue(ctx, holder, kind, &p, &retryIndexRepair)
			continue
		}
		if err := s.runSourceScanTurn(ctx, holder, kind, prefix, &p, step, end, &lastSave); err != nil {
			s.backgroundEvent(kind, "checkpoint_failed", err)
			return
		}
		if err := s.refreshSourceRetryStatusIfDue(ctx, holder, kind, &p, &retryStatus); err != nil {
			s.backgroundEvent(kind, "checkpoint_failed", err)
			return
		}
		s.runSourceRetryIndexRepairIfDue(ctx, holder, kind, &p, &retryIndexRepair)
	}
}

func (s *Service) beginSweepInitialization(ctx context.Context, kind string) (context.Context, func(), bool) {
	if scheduledCleanupKind(kind) {
		unit, release, admitted := s.beginBackgroundUnit(ctx, kind, 5*time.Second)
		if admitted && retentionCleanupKind(kind) {
			unit = withHistoryCleanupRequestBudget(unit, historyCleanupStorageRequests)
		}
		return unit, release, admitted
	}
	unit, cancel := context.WithTimeout(ctx, 5*time.Second)
	return unit, cancel, true
}

func (s *Service) loadSourceSweepState(ctx context.Context, holder lease.Lease, kind string) (sourceSweepCheckpoint, error) {
	initial, cancel, admitted := s.beginSweepInitialization(ctx, kind)
	if !admitted {
		return sourceSweepCheckpoint{}, ctx.Err()
	}
	defer cancel()
	initial = inventory.WithWriteGuard(initial, func(check context.Context) error {
		return lease.NewManager(s.store).Validate(check, holder)
	})
	p, _, err := inventory.Read[sourceSweepCheckpoint](initial, s.store, sourceSweepKey(kind))
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return sourceSweepCheckpoint{}, err
	}
	prepareTerminalHistoryIndexBackfill(kind, &p)
	if p.Backoff == nil {
		p.Backoff = map[string]entityBackoff{}
	}
	if p.Round == 0 {
		p.Round = 1
	}
	if p.Status.StartedAt.IsZero() {
		p.Status.StartedAt = time.Now().UTC()
	}
	p.Status.Owner, p.Status.Fence, p.Status.Resumability = holder.Owner, holder.FencingToken, "durable_checkpoint"
	if p.Status.RunID == "" {
		p.Status.RunID = requestID()
	}
	if err := importSourceSweepBackoff(initial, s, kind, &p, 16); err != nil {
		s.backgroundEvent(kind, "retry_migration_failed", err)
	}
	return p, nil
}

func knownSourceRetryAt(probed, observed, now time.Time) time.Time {
	if !observed.IsZero() && !observed.After(now) && (probed.IsZero() || observed.Before(probed)) {
		return observed
	}
	return probed
}
