package app

import (
	"context"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/workqueue"
	"strings"
	"time"
)

type queueSweepCheckpoint struct {
	Cursor           inventory.Cursor `json:"cursor"`
	Status           workqueue.Status `json:"status"`
	ScanFailed       bool             `json:"scanFailed"`
	RepairFailed     *bool            `json:"repairFailed,omitempty"`
	RepairRetryEntry bool             `json:"repairRetryEntry,omitempty"`
	RepairSkips      int              `json:"repairSkips,omitempty"`
	NextRound        time.Time        `json:"nextRound"`
	Fence            uint64           `json:"fence"`
}

func (state *queueSweepCheckpoint) resetCompletedSweep(next time.Time) {
	state.Cursor, state.Status = inventory.Cursor{}, workqueue.NewStatus(time.Now().UTC())
	state.ScanFailed, state.RepairFailed, state.RepairRetryEntry, state.RepairSkips = false, nil, false, 0
	state.NextRound = next
}

func recordQueueStatusError(status *workqueue.Status, entity string, err error) {
	status.ErrorAt, status.ErrorClass, status.ErrorEntity = time.Now().UTC(), diagnosticReason(err), entity
	status.ErrorPhase, status.ErrorRecovered, status.Complete = 0, false, false
}

type queueStatusErrorRecovery struct {
	nextNotifyRead time.Time
}

func (r *queueStatusErrorRecovery) recover(ctx context.Context, q workqueue.Queue, kind string, status *workqueue.Status, old workqueue.Status) {
	if old.ErrorAt.After(status.ErrorAt) {
		status.ErrorAt, status.ErrorClass, status.ErrorEntity = old.ErrorAt, old.ErrorClass, old.ErrorEntity
		status.ErrorPhase, status.ErrorRecovered = old.ErrorPhase, old.ErrorRecovered
	}
	if status.ErrorAt.IsZero() || status.ErrorAt.After(old.ErrorAt) || status.ErrorRecovered {
		return
	}
	id := queueErrorJobID(kind, status.ErrorEntity)
	if id == "" || ctx.Err() != nil {
		return
	}
	if kind == "notify" {
		now := time.Now()
		if now.Before(r.nextNotifyRead) {
			return
		}
		// A single probe slot bounds reads even when the reported error identity changes.
		r.nextNotifyRead = now.Add(30 * time.Second)
		bounded, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		ctx = bounded
	}
	if previous, err := q.Read(ctx, kind, id); err == nil {
		status.ErrorRecovered = previous.State == "done"
	}
}

func queueErrorJobID(kind, entity string) string {
	prefix := workqueue.Prefix + "jobs/" + kind + "/"
	if path, ok := strings.CutPrefix(entity, prefix); ok {
		entity = strings.TrimSuffix(path, ".json")
	} else if kind == "notify" {
		if path, ok := strings.CutPrefix(entity, workqueue.Prefix+"runnable/notify/"); ok {
			if parts := strings.Split(path, "/"); len(parts) == 3 && len(parts[1]) == 64 {
				entity = parts[1]
			}
		}
	}
	if strings.Contains(entity, "/") {
		return ""
	}
	return entity
}

func queueCheckpointKey(kind string) string {
	return workqueue.Prefix + "queue-checkpoints/" + kind + ".json"
}

func (s *Service) saveQueueSweep(ctx context.Context, holder lease.Lease, kind string, state queueSweepCheckpoint) error {
	ctx = inventory.WithWriteGuard(ctx, func(ctx context.Context) error { return lease.NewManager(s.store).Validate(ctx, holder) })
	summary := state.Status
	state.Fence = holder.FencingToken
	if state.Cursor.Done {
		state.resetCompletedSweep(time.Now().Add(time.Second))
	}
	if err := inventory.Update(ctx, s.store, queueCheckpointKey(kind), func(value *queueSweepCheckpoint) error {
		if value.Fence > holder.FencingToken {
			return lease.ErrLost
		}
		*value = state
		return nil
	}); err != nil {
		return err
	}
	return inventory.Update(ctx, s.store, workqueue.Prefix+"status/"+kind+".json", func(value *workqueue.Status) error {
		if value.LeaseFence > holder.FencingToken {
			return lease.ErrLost
		}
		*value = summary
		return nil
	})
}

func (s *Service) runBackgroundQueue(ctx context.Context, kind string, step backgroundStep) {
	settings := s.cfg.Background.Effective()
	manager := lease.NewManager(s.store)
	probeInterval := min(time.Second, settings.QueueLeaseTTL/3)
	for ctx.Err() == nil {
		bounded, finish := backgroundLeaseContext(ctx, kind, "lease_acquisition", backgroundLeaseCallBudget)
		holder, err := manager.Acquire(bounded, "background/queue/"+kind, s.instanceID+"/"+requestID(), settings.QueueLeaseTTL)
		finish()
		if err == nil {
			leaderCtx, _, release, _ := holdBackgroundLeaseWithRenewal(ctx, kind, manager, holder, settings.QueueLeaseTTL, settings.QueueLeaseRenewal, func(stage string, err error) { s.backgroundEvent(kind, stage, err) })
			s.runBackgroundQueueLeader(leaderCtx, holder, kind, step)
			_ = release()
		} else if !errors.Is(err, lease.ErrHeld) {
			s.backgroundEvent(kind, "lease_wait", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(probeInterval):
		}
	}
}
