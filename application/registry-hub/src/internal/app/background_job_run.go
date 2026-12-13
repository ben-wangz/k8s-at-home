package app

import (
	"context"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
	"time"
)

func (s *Service) processBackgroundJob(ctx, unitCtx, pollUnit context.Context, cancelPoll func(), holder lease.Lease, q workqueue.Queue, job *workqueue.Job, step backgroundStep) (err error, proceed, healthy bool) {
	kind := job.Kind
	if job.State == "running" {
		job.PreviousLeaseOwner = job.LeaseOwner
	}
	job.LeaseOwner = s.instanceID
	if timing, ok := unitCtx.Value(diagnosticContextKey{}).(backgroundDiagnosticContext); ok {
		job.RunID, job.AdmissionWaitSeconds, job.ExecutionBudgetSeconds = timing.RunID, timing.Admission, timing.Budget
	}
	waiting, waitErr := s.prepareQueueDependency(pollUnit, q, job)
	if waitErr != nil || waiting {
		err = waitErr
	} else if job.State == "done" {
		err = q.Archive(pollUnit, *job)
	} else if claimed, claimErr := q.ClaimFor(pollUnit, *job, queueClaimDuration(unitCtx, kind)); claimErr == nil {
		cancelPoll()
		*job = claimed
		if timing, ok := unitCtx.Value(diagnosticContextKey{}).(backgroundDiagnosticContext); ok {
			timing.WorkID, timing.AttemptID = job.ID, job.AttemptID
			unitCtx = context.WithValue(unitCtx, diagnosticContextKey{}, timing)
		}
		unitCtx = context.WithValue(unitCtx, storageOperationIDKey{}, job.ID)
		started := time.Now()
		if s.metrics != nil && claimed.Fence == 1 {
			if !job.EnqueuedAt.IsZero() {
				s.metrics.backgroundWait.WithLabelValues(kind).Observe(max(0, time.Since(job.EnqueuedAt).Seconds()))
			}
		}
		guarded := inventory.WithWriteGuard(unitCtx, func(ctx context.Context) error { return q.Validate(ctx, claimed) })
		progress, done, processErr := step(guarded, job)
		if !s.resumeDownloadCleanupForCheckpoint(ctx, unitCtx, job.LeaseUntil) {
			return nil, false, false
		}
		processErr = s.dependencyResult(processErr)
		job.ExecutionDurationSeconds = time.Since(started).Seconds()
		if timing, ok := unitCtx.Value(diagnosticContextKey{}).(backgroundDiagnosticContext); ok {
			job.RunID, job.AdmissionWaitSeconds, job.ExecutionBudgetSeconds = timing.RunID, timing.Admission, timing.Budget
			job.TimeoutScope = "unknown"
			if processErr != nil && unitCtx.Err() != nil {
				job.TimeoutScope = timing.Scope
			}
		}
		if s.metrics != nil {
			result := "yield"
			if done {
				result = "completed"
			}
			if _, wait := workqueue.Dependency(processErr); wait {
				result = "waiting_dependency"
			} else if processErr != nil {
				result = "error"
			}
			if kind == "notify" && result == "yield" {
				result = "advanced"
			}
			s.metrics.backgroundDuration.WithLabelValues(kind, result).Observe(time.Since(started).Seconds())
		}
		finishCtx, finishCancel := s.backgroundCheckpoint(ctx, kind)
		finishCtx = inventory.WithWriteGuard(finishCtx, func(ctx context.Context) error { return lease.NewManager(s.store).Validate(ctx, holder) })
		err = s.finishBackgroundJob(finishCtx, q, job, progress, done, processErr)
		finishCancel()
		healthy = err == nil && processErr == nil
		if kind == "notify" && healthy && !done {
			s.backgroundEvent(kind, "advanced", nil)
		}
		if _, wait := workqueue.Dependency(processErr); wait {
			s.backgroundEvent(kind, "waiting_dependency", nil)
		} else if processErr != nil {
			event := "retry"
			if job.State == "failed" {
				event = "permanent_failure"
			}
			s.backgroundEvent(kind, event, processErr)
		} else if done && err == nil {
			s.backgroundEvent(kind, "completed", nil)
			s.inventoryDirty.Store(true)
		}
	} else if !errors.Is(claimErr, storage.ErrConditionFailed) {
		err = claimErr
	}
	return err, true, healthy
}
