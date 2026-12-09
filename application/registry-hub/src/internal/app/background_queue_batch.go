package app

import (
	"context"
	"errors"
	"maps"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
	"sync"
	"time"
)

const queueBatchKey = workqueue.Prefix + "queue-checkpoints/batch-v1.json"

var errQueueCheckpointOwnersLost = errors.New("queue checkpoint owners lost")

type queueCheckpointEntry struct {
	Resume  queueSweepCheckpoint `json:"resume"`
	Summary workqueue.Status     `json:"summary"`
}

type pendingQueueCheckpoint struct {
	holder lease.Lease
	entry  queueCheckpointEntry
}

type queueCheckpointBuffer struct {
	mu      sync.Mutex
	pending map[string]*pendingQueueCheckpoint
}

func (s *Service) stageQueueSweep(kind string, holder lease.Lease, state queueSweepCheckpoint) {
	state.Fence = holder.FencingToken
	state.Status.Counts = maps.Clone(state.Status.Counts)
	entry := queueCheckpointEntry{Resume: state, Summary: state.Status}
	if state.Cursor.Done {
		entry.Resume.Cursor = inventory.Cursor{}
		entry.Resume.Status = workqueue.NewStatus(time.Now().UTC())
		entry.Resume.ScanFailed = false
		entry.Resume.NextRound = time.Time{}
	}
	buffer := s.queueCheckpoints
	buffer.mu.Lock()
	buffer.pending[kind] = &pendingQueueCheckpoint{holder, entry}
	buffer.mu.Unlock()
}

func (s *Service) runQueueCheckpointWriter(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.Background.Effective().QueueCheckpointInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			bounded, cancel := s.backgroundCheckpoint(ctx, "queue_checkpoints")
			err := s.flushQueueCheckpoints(bounded)
			cancel()
			if err != nil && ctx.Err() == nil {
				s.backgroundEvent("queue_checkpoints", "checkpoint_failed", err)
			}
		}
	}
}

func (s *Service) flushQueueCheckpoints(ctx context.Context) error {
	buffer := s.queueCheckpoints
	buffer.mu.Lock()
	pending := maps.Clone(buffer.pending)
	buffer.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	manager := lease.NewManager(s.store)
	err := inventory.Update(ctx, s.store, queueBatchKey, func(batch *map[string]queueCheckpointEntry) error {
		changed := false
		for kind, next := range pending {
			if (*batch)[kind].Resume.Fence > next.holder.FencingToken {
				continue
			}
			if err := manager.Validate(ctx, next.holder); errors.Is(err, lease.ErrLost) || errors.Is(err, storage.ErrNotFound) {
				continue
			} else if err != nil {
				return err
			}
			if *batch == nil {
				*batch = map[string]queueCheckpointEntry{}
			}
			(*batch)[kind] = next.entry
			changed = true
		}
		if !changed {
			return errQueueCheckpointOwnersLost
		}
		return nil
	})
	if err != nil && !errors.Is(err, errQueueCheckpointOwnersLost) {
		return err
	}
	buffer.mu.Lock()
	for kind, written := range pending {
		if buffer.pending[kind] == written {
			delete(buffer.pending, kind)
		}
	}
	buffer.mu.Unlock()
	return nil
}

func (s *Service) readQueueSweep(ctx context.Context, kind string) (queueSweepCheckpoint, error) {
	if s.queueCheckpoints != nil {
		batch, _, err := inventory.Read[map[string]queueCheckpointEntry](ctx, s.store, queueBatchKey)
		if entry, ok := batch[kind]; ok {
			return entry.Resume, nil
		}
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return queueSweepCheckpoint{}, err
		}
	}
	prior, _, err := inventory.Read[queueSweepCheckpoint](ctx, s.store, queueCheckpointKey(kind))
	return prior, err
}

func (s *Service) readQueueSummary(ctx context.Context, kind string, batch map[string]queueCheckpointEntry) (workqueue.Status, error) {
	if entry, ok := batch[kind]; ok {
		return entry.Summary, nil
	}
	value, _, err := inventory.Read[workqueue.Status](ctx, s.store, workqueue.Prefix+"status/"+kind+".json")
	return value, err
}
