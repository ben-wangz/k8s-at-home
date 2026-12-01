package app

import (
	"context"
	"registry-hub/internal/lease"
	"registry-hub/internal/scheduler"
	"time"
)

type downloadCleanupTurnKey struct{}

type downloadCleanupTurn struct {
	release  func()
	deadline time.Time
}

const downloadCleanupSharedBudget = 15 * time.Second

func (t *downloadCleanupTurn) pause() {
	if t.release != nil {
		t.release()
		t.release = nil
	}
}

func (s *Service) resumeDownloadCleanupTurn(ctx context.Context) bool {
	turn, _ := ctx.Value(downloadCleanupTurnKey{}).(*downloadCleanupTurn)
	if turn == nil || turn.release != nil {
		return ctx.Err() == nil
	}
	started := time.Now()
	s.updateWorker("download_cleanup", func(state *workerStatus) {
		state.State, state.QueuedAt = "admission", started.UTC()
	})
	release, ok := s.backgroundKindBudget(ctx, "download_cleanup")
	result, phase := "cancelled", "idle"
	if ok {
		turn.release = release
		turn.deadline = time.Now().Add(downloadCleanupSharedBudget)
		result, phase = "admitted", "execution"
	}
	wait := time.Since(started).Seconds()
	if s.metrics != nil && s.metrics.backgroundAdmission != nil {
		s.metrics.backgroundAdmission.WithLabelValues("download_cleanup", result).Observe(wait)
	}
	s.updateWorker("download_cleanup", func(state *workerStatus) {
		state.State, state.QueuedAt, state.AdmissionWaitSeconds = phase, time.Time{}, wait
	})
	return ok
}

func (s *Service) resumeDownloadCleanupForCheckpoint(parent, unit context.Context, claimUntil time.Time) bool {
	turn, ok := unit.Value(downloadCleanupTurnKey{}).(*downloadCleanupTurn)
	if !ok {
		return true
	}
	claim, cancel := context.WithDeadline(parent, claimUntil)
	defer cancel()
	return s.resumeDownloadCleanupTurn(context.WithValue(claim, downloadCleanupTurnKey{}, turn))
}

func (s *Service) beginDownloadCleanupQueueUnit(ctx context.Context) (context.Context, func(), bool) {
	if s.backgroundScheduler == nil {
		return s.beginCachePayloadUnit(ctx, "download_cleanup")
	}
	var permit scheduler.Permit
	unit, finish, ok := s.beginAdmittedUnit(ctx, "download_cleanup", s.cacheVerificationBudget(), func(admission context.Context) (func(), bool) {
		var acquired bool
		permit, acquired = s.backgroundScheduler.AcquirePermit(admission, scheduler.Request{
			Key: "download_cleanup", Class: scheduler.Cleanup, TryResource: s.tryCleanupPayload(admission, "download_cleanup"),
		})
		if !acquired {
			return nil, false
		}
		return permit.Release, true
	})
	if !ok {
		return nil, nil, false
	}
	turn := &downloadCleanupTurn{release: permit.ReleaseScheduling, deadline: time.Now().Add(downloadCleanupSharedBudget)}
	return context.WithValue(unit, downloadCleanupTurnKey{}, turn), func() {
		finish()
		turn.pause()
	}, true
}

func (s *Service) tryCleanupPayload(ctx context.Context, kind string) func() (func(), bool) {
	return func() (func(), bool) {
		if s.recoveryBlocked() {
			s.observeQueueDependency(kind)
			return nil, false
		}
		release, ok := s.acquireSolidificationSlot(ctx, false)
		s.updateWorker(kind, func(state *workerStatus) {
			state.WaitReason, state.DependencyGeneration = "", ""
			if !ok && ctx.Err() == nil {
				state.WaitReason = "payload_capacity"
			}
		})
		return release, ok
	}
}

func downloadCleanupSharedContext(ctx context.Context, scope string) (context.Context, context.CancelFunc) {
	if turn, ok := ctx.Value(downloadCleanupTurnKey{}).(*downloadCleanupTurn); ok {
		bounded, cancel := context.WithDeadline(ctx, turn.deadline)
		timing, _ := ctx.Value(diagnosticContextKey{}).(backgroundDiagnosticContext)
		timing.Scope, timing.Budget = scope, downloadCleanupSharedBudget.Seconds()
		return context.WithValue(bounded, diagnosticContextKey{}, timing), cancel
	}
	return ctx, func() {}
}

func (s *Service) acquireDownloadProofLease(ctx context.Context, identity string) (context.Context, lease.Lease, func() error, error) {
	shared, cancelShared := downloadCleanupSharedContext(ctx, "cleanup_preparation")
	defer cancelShared()
	operation, cancelOperation := backgroundLeaseContext(shared, "download_cleanup", "lease_acquisition", backgroundLeaseCallBudget)
	defer cancelOperation()
	manager := s.tasks.Leases()
	current, err := manager.Acquire(operation, "objects/"+identity, "committed-cleanup-"+requestID(), objectLeaseTTL)
	if err != nil {
		return nil, lease.Lease{}, nil, err
	}
	return s.holdBackgroundLease(ctx, "download_cleanup", manager, current, objectLeaseTTL)
}
