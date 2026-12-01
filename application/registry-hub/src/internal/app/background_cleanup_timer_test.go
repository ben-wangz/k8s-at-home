package app

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestSharedCleanupTimerReschedulesAndCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := &Service{cleanupTimers: newCleanupTimers()}
		go s.cleanupTimers.run(ctx)
		start := time.Now()
		later, cancelLater := s.cleanupTimers.register(start.Add(time.Minute))
		defer cancelLater()
		synctest.Wait()
		if got := s.waitForCleanup(ctx, "", start.Add(time.Second), nil, nil); got != cleanupDue || time.Since(start) != time.Second {
			t.Fatalf("earlier timer: wake=%v elapsed=%v", got, time.Since(start))
		}
		select {
		case <-later:
			t.Fatal("later timer fired early")
		default:
		}
		wake := make(chan struct{}, 1)
		result := make(chan cleanupWake, 1)
		go func() { result <- s.waitForCleanup(ctx, "", start.Add(time.Hour), wake, nil) }()
		synctest.Wait()
		wake <- struct{}{}
		if got := <-result; got != cleanupSourceWake {
			t.Fatalf("source wake returned %v", got)
		}
		go func() { result <- s.waitForCleanup(ctx, "", start.Add(time.Hour), nil, nil) }()
		synctest.Wait()
		cancel()
		if got := <-result; got != cleanupStopped {
			t.Fatalf("cancellation returned %v", got)
		}
		s.cleanupTimers.mu.Lock()
		defer s.cleanupTimers.mu.Unlock()
		if len(s.cleanupTimers.pending) != 1 {
			t.Fatal("interrupted waits leaked timer registrations")
		}
	})
}

func TestCleanupScheduleHonorsRetryBackoffWhileRotating(t *testing.T) {
	now := time.Now()
	schedule := cleanupSweepSchedule{
		retryAt: now.Add(-time.Minute), retryDispatch: sourceRetryDispatchState{after: now.Add(time.Second)},
		probeAt: now.Add(time.Hour), retryStatus: sourceRetryStatusRefreshState{nextAt: now.Add(time.Hour)},
	}
	if got := schedule.nextActivity(now, now, true); got != cleanupScan {
		t.Fatalf("first activity = %v, want scan", got)
	}
	if got := schedule.nextActivity(now, now, true); got != cleanupRepair {
		t.Fatalf("second activity = %v, want repair", got)
	}
	schedule.retryRepair.nextAt = now.Add(time.Hour)
	if got := schedule.nextDue(now.Add(time.Hour), true); !got.Equal(schedule.retryDispatch.after) {
		t.Fatalf("next due = %v, want dispatch backoff %v", got, schedule.retryDispatch.after)
	}
	if got := schedule.nextActivity(schedule.retryDispatch.after, now, true); got != cleanupScan {
		t.Fatalf("third activity = %v, want scan", got)
	}
	if got := schedule.nextActivity(schedule.retryDispatch.after, now, true); got != cleanupRetry {
		t.Fatalf("fourth activity = %v, want retry", got)
	}
}
