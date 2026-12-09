package app

import (
	"context"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/workqueue"
	"time"
)

type queueSweepCheckpoint struct {
	Cursor     inventory.Cursor `json:"cursor"`
	Status     workqueue.Status `json:"status"`
	ScanFailed bool             `json:"scanFailed"`
	NextRound  time.Time        `json:"nextRound"`
	Fence      uint64           `json:"fence"`
}

func queueCheckpointKey(kind string) string {
	return workqueue.Prefix + "queue-checkpoints/" + kind + ".json"
}

func (s *Service) saveQueueSweep(ctx context.Context, holder lease.Lease, kind string, state queueSweepCheckpoint) error {
	ctx = inventory.WithWriteGuard(ctx, func(ctx context.Context) error { return lease.NewManager(s.store).Validate(ctx, holder) })
	summary := state.Status
	state.Fence = holder.FencingToken
	if state.Cursor.Done {
		state.Cursor, state.Status = inventory.Cursor{}, workqueue.NewStatus(time.Now().UTC())
		state.ScanFailed = false
		state.NextRound = time.Now().Add(time.Second)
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
