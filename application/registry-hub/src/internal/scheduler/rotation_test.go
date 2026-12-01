package scheduler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func enqueueTurn(s *Scheduler, ctx context.Context, request Request) <-chan func() {
	result := make(chan func(), 1)
	go func() {
		release, _ := s.Acquire(ctx, request)
		result <- release
	}()
	synctest.Wait()
	return result
}

func TestPacedCleanupRotatesWhileOrdinaryQueueStaysFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(2, 1, true)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a := enqueueTurn(s, ctx, Request{Urgent: true})
		b := enqueueTurn(s, ctx, Request{Urgent: true})
		if got := s.Status(Ordinary); got.Running != 0 || got.Pending != 2 {
			t.Fatalf("work reserved slots before a pacing tick: %+v", got)
		}
		s.Tick()
		s.Tick()
		releaseA, releaseB := awaitAdmission(t, a), awaitAdmission(t, b)
		defer releaseB()

		var ready []<-chan func()
		for _, key := range []string{"events", "receipts", "manual"} {
			ready = append(ready, enqueueTurn(s, ctx, Request{Key: key, Class: Cleanup}))
		}
		ordinary := enqueueTurn(s, ctx, Request{Urgent: true})
		for range 10 {
			s.Promote("events")
		}
		time.Sleep(3 * time.Second)
		if got := s.Status(Cleanup); got.Pending != len(ready) || got.OldestWait != 3*time.Second {
			t.Fatalf("cleanup wakeups changed queue position or age: %+v", got)
		}
		releaseA()
		var repeated <-chan func()
		for i, turn := range ready {
			s.Tick()
			release := awaitAdmission(t, turn)
			pending := len(ready) - i - 1
			if repeated != nil {
				pending++
			}
			if got := s.Status(Cleanup); got.Running != 1 || got.Pending != pending {
				t.Fatalf("cleanup turn %d: %+v", i, got)
			}
			release()
			if i == 0 {
				repeated = enqueueTurn(s, ctx, Request{Key: "events", Class: Cleanup})
			}
		}
		s.Tick()
		awaitAdmission(t, repeated)()
		s.Tick()
		releaseB()
		awaitAdmission(t, ordinary)()
	})
}

func TestPacedCleanupLeavesATurnForOrdinaryWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(2, 1, true)
		ordinary := enqueueTurn(s, t.Context(), Request{Urgent: true})
		first := enqueueTurn(s, t.Context(), Request{Key: "events", Class: Cleanup})
		second := enqueueTurn(s, t.Context(), Request{Key: "receipts", Class: Cleanup})
		s.Tick()
		awaitAdmission(t, first)()
		s.Tick()
		release := awaitAdmission(t, ordinary)
		s.Tick()
		awaitAdmission(t, second)()
		release()
	})
}

func TestCancellationAfterCleanupGrantReturnsBothLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(2, 1, true)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		resourceReady, continueResource := make(chan struct{}), make(chan struct{})
		releases := 0
		first := enqueueTurn(s, ctx, Request{Class: Cleanup, TryResource: func() (func(), bool) {
			close(resourceReady)
			<-continueResource
			return func() { releases++ }, true
		}})
		remaining := enqueueTurn(s, t.Context(), Request{Class: Cleanup})
		s.Tick()
		<-resourceReady
		cancel()
		close(continueResource)
		if release := <-first; release != nil {
			t.Fatal("cancelled waiter received a permit")
		}
		if releases != 1 {
			t.Fatalf("cancelled grant released resource %d times", releases)
		}
		release := awaitAdmission(t, remaining)
		release()
		release()
		if got := s.Status(Cleanup); got.Pending != 0 || got.Running != 0 {
			t.Fatalf("cleanup capacity leaked: %+v", got)
		}
	})
}
