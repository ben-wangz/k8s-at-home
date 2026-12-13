package app

import (
	"context"
	"encoding/json"
	"errors"
	"registry-hub/internal/diagnostics"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
	"strings"
	"time"
)

type backgroundStep func(context.Context, *workqueue.Job) (any, bool, error)

func (s *Service) runBackgroundQueueLeader(ctx context.Context, holder lease.Lease, kind string, step backgroundStep) {
	q := s.backgroundQueue()
	cursor := inventory.Cursor{}
	status := workqueue.NewStatus(time.Now().UTC())
	lastSave := time.Time{}
	scanFailed := false
	nextRound := time.Time{}
	idleDelay := time.Duration(0)
	idleQueue := false
	immediate := false
	notifyRepairAt := time.Time{}
	var notifyScan workqueue.NotificationScan
	initial, initialCancel, admitted := s.beginSweepInitialization(ctx, kind)
	if !admitted {
		return
	}
	prior, readErr := s.readQueueSweep(initial, kind)
	initialCancel()
	if readErr == nil {
		cursor, status, scanFailed, nextRound = prior.Cursor, prior.Status, prior.ScanFailed, prior.NextRound
	} else if !errors.Is(readErr, storage.ErrNotFound) {
		s.backgroundEvent(kind, "checkpoint_read_failed", readErr)
		return
	}

	for ctx.Err() == nil {
		wake := s.waitForQueueTurn(ctx, kind, nextRound, nil, immediate)
		immediate = false
		switch wake {
		case cleanupStopped:
			return
		case cleanupSourceWake:
			nextRound, idleDelay = time.Time{}, 0
			idleQueue = false
		}
		if time.Now().Before(nextRound) {
			continue
		}
		admission := queueIdleContext(ctx, idleQueue)
		unitCtx, release, admitted := s.beginQueueUnit(admission, kind)
		if !admitted {
			nextRound = time.Now().Add(time.Second)
			continue
		}
		unitCtx = inventory.WithWriteGuard(unitCtx, func(ctx context.Context) error { return lease.NewManager(s.store).Validate(ctx, holder) })
		pollUnit, cancelPoll := downloadCleanupSharedContext(unitCtx, "cleanup_poll")
		pollCtx := context.WithValue(pollUnit, storagePurposeKey{}, "queue_poll")
		var entry storage.Entry
		var job workqueue.Job
		var indexedDue time.Time
		var notifyLookupErr error
		var ok bool
		var err error
		if kind == "notify" {
			if !time.Now().Before(notifyRepairAt) {
				if repairErr := s.repairNotificationQueue(pollCtx, q, &cursor, &status); repairErr != nil {
					scanFailed = true
					s.backgroundEvent(kind, "index_repair_deferred", repairErr)
				}
			}
			job, indexedDue, err = q.NextNotification(pollCtx, time.Now(), &notifyScan)
			notifyLookupErr = err
			if notifyScan.SkippedErr != nil {
				s.recordNotificationScanIssue(&status, notifyScan)
				scanFailed = true
			}
			ok = job.ID != ""
			if ok {
				entry.Key = workqueue.Key(kind, job.ID)
			}
		} else {
			entry, ok, err = cursor.Peek(pollCtx, s.store, workqueue.Prefix+"jobs/"+kind+"/", 32)
			if err == nil && ok {
				id := strings.TrimSuffix(entry.Key[strings.LastIndex(entry.Key, "/")+1:], ".json")
				job, err = q.Read(pollUnit, kind, id)
			}
		}
		if ok {
			if err == nil {
				var proceed, healthy bool
				err, proceed, healthy = s.processBackgroundJob(ctx, unitCtx, pollUnit, cancelPoll, holder, q, &job, step)
				if !proceed {
					release()
					return
				}
				if kind == "notify" && healthy {
					notifyScan.RevisitHead()
					immediate = true // The next unit acquires its own scheduler permit.
				}
				if kind != "notify" {
					status.Add(job)
				}
				if kind == "download_cleanup" && job.State != "done" {
					var payload downloadCleanupWork
					if json.Unmarshal(job.Payload, &payload) == nil {
						status.PendingBytes += payload.Bytes
					}
				}
			}
			// A corrupt entity must not prevent the rest of the queue from progressing.
			if kind != "notify" {
				cursor.Advance()
			}
		}
		cancelPoll()
		if err != nil {
			scanFailed = true
			s.backgroundEvent(kind, "scan_failed", err)
			status.ErrorAt, status.ErrorClass = time.Now().UTC(), diagnosticReason(err)
			if ok {
				status.ErrorEntity = entry.Key
			}
			status.Complete = false
		}
		empty := cursor.Done && cursor.Entities == 0 && !scanFailed
		checkpointInterval := 5 * time.Second
		if empty {
			checkpointInterval = 30 * time.Second
		}
		if err != nil || cursor.Done && !empty || time.Since(lastSave) >= checkpointInterval {
			checkpointCtx, checkpointCancel := s.backgroundCheckpoint(ctx, kind)
			status.Complete = cursor.Done && !scanFailed
			status.Resumability, status.LeaseOwner, status.LeaseFence, status.CheckpointAt = "durable_checkpoint", holder.Owner, holder.FencingToken, time.Now().UTC()
			if old := prior.Status; old.ErrorAt.After(status.ErrorAt) {
				status.ErrorAt, status.ErrorClass, status.ErrorEntity, status.ErrorRecovered = old.ErrorAt, old.ErrorClass, old.ErrorEntity, old.ErrorRecovered
				status.ErrorPhase = old.ErrorPhase
				if previous, readErr := q.Read(checkpointCtx, kind, old.ErrorEntity); readErr == nil {
					status.ErrorRecovered = previous.State == "done"
				}
			}
			state := queueSweepCheckpoint{Cursor: cursor, Status: status, ScanFailed: scanFailed, NextRound: nextRound}
			if s.queueCheckpoints != nil {
				s.stageQueueSweep(kind, holder, state)
				err = nil
			} else {
				err = s.saveQueueSweep(checkpointCtx, holder, kind, state)
			}
			prior.Status = status
			checkpointCancel()
			if err != nil {
				release()
				s.backgroundEvent(kind, "checkpoint_failed", err)
				return
			}
			lastSave = time.Now()
		}
		if cursor.Done {
			if kind == "notify" {
				notifyRepairAt = time.Now().Add(time.Minute)
			}
			if kind == "inventory" {
				s.projectionBacklog.Store(status.Counts["pending"]+status.Counts["running"]+status.Counts["retry_wait"]+status.Counts["waiting_dependency"]+status.Counts["failed"] >= 10000)
			}
			idleDelay = nextQueuePoll(idleDelay, empty)
			idleQueue = empty
			cursor, status = inventory.Cursor{}, workqueue.NewStatus(time.Now().UTC())
			scanFailed = false
			nextRound = time.Now().Add(idleDelay)
		}
		if kind == "notify" {
			nextRound, idleQueue = notificationQueueTurn(ok, notifyLookupErr, &notifyScan, indexedDue, notifyRepairAt)
		}
		release()
		s.observeQueueDependency(kind)
	}
}

func (s *Service) backgroundEvent(kind, event string, cause error) {
	if s.metrics != nil {
		s.metrics.recordEvent("background_" + kind + "_" + event)
	}
	if errors.Is(cause, errBackgroundAdmissionYield) {
		s.recordBackgroundAdmissionYield(kind)
		return
	}
	if cause != nil && !errors.Is(cause, lease.ErrHeld) && s.logger != nil {
		s.logger.Warn("background work deferred", "work_kind", kind, "event", event, "error_class", storageResult(cause))
	}
	if cause != nil {
		s.recordWorkerObservation(kind, event, cause)
	}
}

func (s *Service) recordBackgroundAdmissionYield(kind string) {
	s.updateWorker(kind, func(current *workerStatus) { current.AdmissionYields++ })
}

func (s *Service) enqueueProjection(ctx context.Context, kind, source string, payload any, at time.Time) error {
	if kind == "inventory" && s.projectionBacklog.Load() {
		s.backgroundEvent(kind, "backpressure", storage.ErrUnavailable)
		return storage.ErrUnavailable
	}
	queueCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	job, err := s.backgroundQueue().Enqueue(queueCtx, kind, source, payload, at)
	if err == nil && kind == "inventory" {
		if manifest, ok := payload.(inventoryManifestWork); ok {
			if recordErr := s.recordProjectionRevision(queueCtx, &job, manifest, job.State == "done"); recordErr != nil {
				s.backgroundEvent(kind, "revision_observation_failed", recordErr)
			}
		}
	}
	if err != nil {
		s.inventoryDirty.Store(true)
		s.backgroundEvent(kind, "enqueue_failed", err)
		raw, _ := json.Marshal(payload)
		association := diagnosticJob(workqueue.Job{Kind: kind, Payload: raw})
		s.emitDiagnosticEvent(diagnostics.Event{Component: "background", Operation: "enqueue", Stage: "durable_handoff", Result: "deferred", WorkKind: kind, WorkID: workqueue.ID(kind, source), Authority: association.Authority, Repository: association.Repository, ImageID: association.ImageID, Digest: association.Digest, TaskID: association.TaskID, IntentID: association.IntentID, Reason: "source_reconciliation_required", ErrorClass: diagnosticReason(err), ErrorSummary: diagnostics.SafeErrorText(err)})
	}
	return err
}
