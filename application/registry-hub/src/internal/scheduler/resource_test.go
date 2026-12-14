package scheduler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestResourceMissReturnsPacingCredit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(2, 1, true)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		blocked := enqueueTurn(s, ctx, Request{Class: Cleanup, TryResource: func() (func(), bool) { return nil, false }})
		ready := enqueueTurn(s, ctx, Request{Class: Cleanup})
		s.Tick()
		awaitAdmission(t, ready)()
		cancel()
		if release := <-blocked; release != nil {
			t.Fatal("cancelled resource waiter received a permit")
		}
	})
}

func TestSharedResourceGrantsCountOnlyWhenCommitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(2, 1, true)
		available := false
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready := enqueueTurn(s, ctx, Request{Class: Ordinary, Urgent: true, TryResource: func() (func(), bool) {
			return func() {}, available
		}})
		s.Tick()
		synctest.Wait()
		if s.Grants(Ordinary, true) != 0 || s.Status(Ordinary).Blocked != 1 {
			t.Fatal("resource-blocked request was counted as a committed grant")
		}
		available = true
		s.ResourceChanged()
		awaitAdmission(t, ready)()
		if s.Grants(Ordinary, true) != 1 || s.Grants(Ordinary, false) != 0 || s.Grants(Cleanup, true) != 0 {
			t.Fatal("resource-backed request did not increment exactly one grant counter")
		}
	})
}

func TestResourceNotificationDuringProbePreservesEligibility(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(2, 1, true)
		attempts := 0
		ready := enqueueTurn(s, t.Context(), Request{Class: Cleanup, TryResource: func() (func(), bool) {
			attempts++
			if attempts == 1 {
				s.ResourceChanged()
				return nil, false
			}
			return func() {}, true
		}})
		s.Tick()
		awaitAdmission(t, ready)()
		if attempts != 2 {
			t.Fatalf("resource acquisition attempts = %d, want 2", attempts)
		}
	})
}

func TestResourceGrantCancelledDuringAcquisition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(2, 1, true)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		releases := 0
		first := enqueueTurn(s, ctx, Request{Class: Cleanup, TryResource: func() (func(), bool) {
			cancel()
			return func() { releases++ }, true
		}})
		ready := enqueueTurn(s, t.Context(), Request{Class: Cleanup})
		s.Tick()
		if release := <-first; release != nil || releases != 1 {
			t.Fatalf("cancelled resource grant: admitted=%t releases=%d", release != nil, releases)
		}
		awaitAdmission(t, ready)()
	})
}

func TestBlockedResourceKeepsOrderAndLetsReadyCleanupRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(2, 1, false)
		release, _ := s.Acquire(t.Context(), Request{Class: Cleanup})
		available, releases := false, 0
		blocked := enqueueTurn(s, t.Context(), Request{Class: Cleanup, TryResource: func() (func(), bool) {
			// Reading status verifies resource acquisition runs outside the scheduler lock.
			s.Status(Cleanup)
			return func() { releases++ }, available
		}})
		ready := enqueueTurn(s, t.Context(), Request{Class: Cleanup})
		release()
		unblockReady := awaitAdmission(t, ready)
		if status := s.Status(Cleanup); status.Blocked != 1 || status.Running != 1 {
			t.Fatalf("unexpected status after resource contention: %+v", status)
		}
		time.Sleep(time.Second)
		newer := enqueueTurn(s, t.Context(), Request{Class: Cleanup})
		available = true
		s.ResourceChanged()
		if status := s.Status(Cleanup); status.OldestWait != time.Second {
			t.Fatalf("resource contention lost the original queue age: %+v", status)
		}
		unblockReady()
		finish := awaitAdmission(t, blocked)
		finish()
		finish()
		awaitAdmission(t, newer)()
		if releases != 1 {
			t.Fatalf("resource released %d times", releases)
		}
	})
}
