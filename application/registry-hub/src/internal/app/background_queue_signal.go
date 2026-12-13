package app

import (
	"context"
	"registry-hub/internal/workqueue"
	"time"
)

func (s *Service) waitForQueueTurn(ctx context.Context, kind string, next time.Time, poll <-chan time.Time, immediate bool) cleanupWake {
	wake := s.backgroundReady[kind]
	if scheduledCleanupKind(kind) {
		return s.waitForCleanup(ctx, kind, next, wake, nil)
	}
	if poll != nil {
		select {
		case <-ctx.Done():
			return cleanupStopped
		case <-poll:
			return cleanupDue
		case <-wake:
			return cleanupSourceWake
		}
	}
	if immediate {
		if ctx.Err() != nil {
			return cleanupStopped
		}
		select {
		case <-wake:
			return cleanupSourceWake
		default:
			return cleanupDue
		}
	}
	timer := time.NewTimer(max(200*time.Millisecond, time.Until(next)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return cleanupStopped
	case <-timer.C:
		return cleanupDue
	case <-wake:
		return cleanupSourceWake
	}
}

func (s *Service) backgroundQueue() workqueue.Queue {
	return workqueue.Queue{Store: s.store, OnRunnable: s.signalBackgroundQueue, BuildFinalSummary: buildBackgroundFinalSummary}
}

func (s *Service) signalBackgroundQueue(kind string) {
	select {
	case s.backgroundReady[kind] <- struct{}{}:
	default:
	}
	if s.backgroundScheduler != nil {
		s.backgroundScheduler.Promote(kind)
	}
}

func nextQueuePoll(idle time.Duration, empty bool) time.Duration {
	if !empty {
		return time.Second
	}
	return min(max(time.Second, idle*2), 5*time.Second)
}
