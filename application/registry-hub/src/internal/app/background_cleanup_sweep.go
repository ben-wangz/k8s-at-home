package app

import (
	"context"
	"registry-hub/internal/lease"
	"time"
)

type cleanupSweepSchedule struct {
	cursor        int
	lastSave      time.Time
	retryAt       time.Time
	probeAt       time.Time
	probeBackoff  time.Duration
	retryDispatch sourceRetryDispatchState
	retryStatus   sourceRetryStatusRefreshState
	retryRepair   sourceRetryIndexRepairState
}

type cleanupSweepActivity int

const (
	cleanupScan cleanupSweepActivity = iota
	cleanupRetry
	cleanupProbe
	cleanupStatus
	cleanupRepair
	cleanupActivityCount
)

func (s *Service) runCleanupSourceSweep(ctx context.Context, holder lease.Lease, kind, prefix string, checkpoint *sourceSweepCheckpoint, step sourceSweepStep, end sourceSweepEnd) {
	durableRetry := sourceSweepUsesDurableRetry(kind)
	var retryWake <-chan struct{}
	if durableRetry {
		retryWake = s.backgroundRetryWake[kind]
	}
	schedule := cleanupSweepSchedule{retryAt: checkpoint.Status.NextRetryAt}
	for ctx.Err() == nil {
		next := schedule.nextDue(checkpoint.NextRound, durableRetry)
		switch s.waitForCleanup(ctx, kind, next, s.backgroundWake[kind], retryWake) {
		case cleanupStopped:
			return
		case cleanupSourceWake:
			checkpoint.IdleRounds = 0
			checkpoint.NextRound = advanceScanWake(checkpoint.NextRound, checkpoint.Status.NextAttemptAt, time.Now())
		case cleanupRetryWake:
			if schedule.probeBackoff == 0 {
				schedule.probeAt = time.Time{}
			}
		}
		now := time.Now()
		if checkpoint.Status.WaitReason == "protection_recovery" && !s.recoveryBlocked() {
			checkpoint.NextRound = time.Time{}
		}
		activity := schedule.nextActivity(now, checkpoint.NextRound, durableRetry)
		var err error
		switch activity {
		case cleanupScan:
			err = s.runSourceScanTurn(ctx, holder, kind, prefix, checkpoint, step, end, &schedule.lastSave)
		case cleanupRetry:
			_, err = s.dispatchScheduledSourceRetry(ctx, holder, kind, checkpoint, step, schedule.retryAt, false, &schedule.retryDispatch)
		case cleanupProbe:
			s.refreshCleanupRetrySchedule(ctx, kind, &schedule)
		case cleanupStatus:
			observedAt := schedule.retryStatus.observedAt
			err = s.refreshSourceRetryStatusIfDue(ctx, holder, kind, checkpoint, &schedule.retryStatus)
			if !schedule.retryStatus.observedAt.Equal(observedAt) {
				schedule.retryAt = checkpoint.Status.NextRetryAt
			}
		case cleanupRepair:
			s.runSourceRetryIndexRepairIfDue(ctx, holder, kind, checkpoint, &schedule.retryRepair)
		}
		if err != nil {
			s.backgroundEvent(kind, "checkpoint_failed", err)
			return
		}
	}
}

func (s *cleanupSweepSchedule) nextDue(scanAt time.Time, durableRetry bool) time.Time {
	next := scanAt
	if !durableRetry {
		return next
	}
	for _, due := range []time.Time{s.probeAt, s.retryStatus.nextAt, s.retryRepair.nextAt} {
		if due.Before(next) {
			next = due
		}
	}
	if due := s.retryAt; !due.IsZero() {
		if s.retryDispatch.after.After(due) {
			due = s.retryDispatch.after
		}
		if due.Before(next) {
			next = due
		}
	}
	return next
}

func (s *cleanupSweepSchedule) nextActivity(now, scanAt time.Time, durableRetry bool) cleanupSweepActivity {
	ready := [cleanupActivityCount]bool{cleanupScan: !now.Before(scanAt)}
	if durableRetry {
		ready[cleanupRetry] = !s.retryAt.IsZero() && !now.Before(s.retryAt) && !now.Before(s.retryDispatch.after)
		ready[cleanupProbe] = !now.Before(s.probeAt)
		ready[cleanupStatus] = !now.Before(s.retryStatus.nextAt)
		ready[cleanupRepair] = !now.Before(s.retryRepair.nextAt)
	}
	for offset := range ready {
		index := (s.cursor + offset) % len(ready)
		if ready[index] {
			s.cursor = (index + 1) % len(ready)
			return cleanupSweepActivity(index)
		}
	}
	return cleanupActivityCount
}

func (s *Service) refreshCleanupRetrySchedule(ctx context.Context, kind string, state *cleanupSweepSchedule) {
	dueAt, stage, err := s.probeSourceRetrySchedule(ctx, kind)
	now := time.Now()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		s.backgroundEvent(kind, stage, err)
		state.probeBackoff = min(max(time.Second, 2*state.probeBackoff), sourceRetryScheduleBackoffMax)
		state.probeAt = now.Add(state.probeBackoff)
		return
	}
	state.retryAt = dueAt
	state.probeAt = now.Add(sourceRetryScheduleReconcileInterval)
	state.probeBackoff = 0
}
