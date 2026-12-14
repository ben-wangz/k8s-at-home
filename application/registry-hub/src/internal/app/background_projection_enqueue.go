package app

import (
	"context"
	"encoding/json"
	"registry-hub/internal/diagnostics"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
	"time"
)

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
