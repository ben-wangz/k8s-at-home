package app

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"registry-hub/internal/scheduler"
)

func TestObjectLeaseWakeContention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := &Service{backgroundScheduler: scheduler.New(2, 1, true), objectLeaseWakes: make(chan objectLeaseWakeHint, objectLeaseWakeLimit)}
		var workers sync.WaitGroup
		var normal, cleanup, notify int
		start := func(request scheduler.Request, grants *int, n int) {
			for range n {
				workers.Go(func() {
					for ctx.Err() == nil {
						release, ok := s.backgroundScheduler.Acquire(ctx, request)
						if !ok {
							return
						}
						// Each class has at most one grant per simulated tick.
						(*grants)++
						release()
					}
				})
			}
		}
		start(scheduler.Request{Class: scheduler.Ordinary}, &normal, 13)
		start(scheduler.Request{Class: scheduler.Cleanup}, &cleanup, 22)
		start(scheduler.Request{Key: "notify", Class: scheduler.Ordinary, Urgent: true}, &notify, 1)
		defer func() { cancel(); workers.Wait() }()
		ticks := make(chan time.Time, 1)
		first := objectLeaseResourcePrefix("objects/first")
		second := objectLeaseResourcePrefix("objects/second")
		seen := make(map[string]time.Time)
		workers.Go(func() {
			s.runObjectLeaseWakeLoop(ctx, ticks, func(_ context.Context, prefix, _ string) (string, bool) {
				seen[prefix] = time.Now()
				return "", false
			})
		})
		initial := time.Now()
		s.signalObjectLeaseRelease("objects/first")
		advance := func(count int) {
			for range count {
				time.Sleep(100 * time.Millisecond)
				s.backgroundScheduler.Tick()
				synctest.Wait()
			}
		}
		advance(50)
		if at := seen[first]; at.IsZero() || at.Sub(initial) > 2*time.Second {
			t.Fatalf("first directed scan = %v", at)
		}
		fallbackAt := time.Now()
		ticks <- fallbackAt
		synctest.Wait()
		advance(2)
		if !seen[objectLeaseWaitPrefix].IsZero() || s.backgroundScheduler.Status(scheduler.Ordinary).Pending < 2 {
			t.Fatal("fixture did not leave fallback queued at the second signal")
		}
		secondAt := time.Now()
		s.signalObjectLeaseRelease("objects/second")
		synctest.Wait()
		advance(150)
		directed, fallback := seen[second], seen[objectLeaseWaitPrefix]
		if directed.IsZero() || directed.Sub(secondAt) > 2*time.Second || fallback.IsZero() || fallback.Sub(fallbackAt) > 15*time.Second || !directed.Before(fallback) {
			t.Fatalf("second directed scan = %v, fallback scan = %v, due = %v", directed, fallback, fallbackAt)
		}
		if normal == 0 || cleanup == 0 || notify == 0 {
			t.Fatalf("competing queues stalled: ordinary=%d cleanup=%d notify=%d", normal, cleanup, notify)
		}
		cancel()
		workers.Wait()
		assertWakeSchedulerIdle(t, s)
	})
}

func TestObjectLeaseWakeSerializesPagesAndCancels(t *testing.T) {
	for _, mode := range []string{"fallback_holds_page", "cancel_waiting", "cancel_in_scan", "cancel_result_send", "no_scheduler"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testObjectLeaseWakeLifecycle(t, mode) })
		})
	}
}

func testObjectLeaseWakeLifecycle(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &Service{backgroundScheduler: scheduler.New(2, 1, true), objectLeaseWakes: make(chan objectLeaseWakeHint, 2)}
	var workers sync.WaitGroup
	if mode == "cancel_result_send" {
		pages, _ := s.startObjectLeaseWakeLane(ctx, &workers, objectLeaseWakeDirected, func(context.Context, string, string) (string, bool) { return "", false })
		pages <- objectLeaseWakePage{}
		synctest.Wait()
		s.backgroundScheduler.Tick()
		synctest.Wait()
		assertWakeSchedulerIdle(t, s)
		cancel()
		workers.Wait()
		return
	}
	if mode == "no_scheduler" {
		s.backgroundScheduler = nil
		s.backgroundSlots = make(chan struct{}, 2)
	}
	ticks := make(chan time.Time, 1)
	fallbackStarted, directedStarted := false, false
	gate := make(chan struct{})
	workers.Go(func() {
		s.runObjectLeaseWakeLoop(ctx, ticks, func(unit context.Context, prefix, _ string) (string, bool) {
			if prefix == objectLeaseWaitPrefix {
				fallbackStarted = true
				select {
				case <-gate:
				case <-unit.Done():
				}
			} else {
				directedStarted = true
			}
			return "", false
		})
	})
	ticks <- time.Now()
	synctest.Wait()
	if mode == "cancel_waiting" {
		if fallbackStarted || s.backgroundScheduler.Status(scheduler.Ordinary).Pending != 1 {
			t.Fatal("fallback did not wait for a permit")
		}
	} else {
		if s.backgroundScheduler != nil {
			s.backgroundScheduler.Tick()
		}
		synctest.Wait()
		if !fallbackStarted {
			t.Fatal("fallback did not enter storage")
		}
		s.signalObjectLeaseRelease("objects/second")
		synctest.Wait()
		if s.backgroundScheduler != nil {
			s.backgroundScheduler.Tick()
		}
		synctest.Wait()
		if directedStarted {
			t.Fatal("directed page overlapped the executing fallback page")
		}
		if mode == "fallback_holds_page" || mode == "no_scheduler" {
			close(gate)
			if mode == "no_scheduler" {
				time.Sleep(100 * time.Millisecond)
			}
			synctest.Wait()
			if !directedStarted {
				t.Fatal("directed scan did not resume after the fallback released the page")
			}
		}
	}
	cancel()
	workers.Wait()
	assertWakeSchedulerIdle(t, s)
}

func assertWakeSchedulerIdle(t *testing.T, s *Service) {
	t.Helper()
	if s.objectLeasePageRunning.Load() || len(s.backgroundSlots) != 0 {
		t.Fatal("object lease wake leaked page capacity")
	}
	if s.backgroundScheduler != nil {
		for _, class := range []scheduler.Class{scheduler.Ordinary, scheduler.Cleanup} {
			if status := s.backgroundScheduler.Status(class); status.Pending != 0 || status.Running != 0 {
				t.Fatalf("scheduler leaked capacity or queued work: %+v", status)
			}
		}
	}
}

func TestObjectLeaseDirectedQueueRetainsOldestAndBoundsResources(t *testing.T) {
	var q objectLeaseDirectedQueue
	now := time.Now()
	q.add(objectLeaseWakeHint{"objects/first", now})
	for i := 1; i < objectLeaseWakeLimit; i++ {
		q.add(objectLeaseWakeHint{fmt.Sprintf("objects/%d", i), now})
	}
	q.active, q.ready, q.started = q.ready[0], q.ready[1:], &objectLeaseWakeStart{done: make(chan struct{})}
	if got := q.add(objectLeaseWakeHint{"objects/overflow", now}); got != "dropped_capacity" {
		t.Fatalf("overflow result = %s", got)
	}
	if got := q.add(objectLeaseWakeHint{"objects/first", now.Add(time.Second)}); got != "coalesced" || !q.active.rescanAt.IsZero() || !q.oldest().Equal(now) {
		t.Fatal("an initial queued duplicate did not coalesce")
	}
	q.started = alreadyStartedWakePage(now.Add(1500 * time.Millisecond))
	q.add(objectLeaseWakeHint{"objects/first", now.Add(-time.Second)})
	if !q.active.rescanAt.IsZero() || !q.active.unservedAt.Equal(now.Add(-time.Second)) {
		t.Fatal("a delayed pre-scan hint did not coalesce with the first scan")
	}
	q.add(objectLeaseWakeHint{"objects/first", now.Add(2 * time.Second)})
	q.add(objectLeaseWakeHint{"objects/first", now.Add(3 * time.Second)})
	q.finish(objectLeaseWakeResult{after: "cursor"})
	cursor := q.ready[len(q.ready)-1]
	if cursor.after != "cursor" || !cursor.rescanAt.Equal(now.Add(2*time.Second)) || !cursor.unservedAt.IsZero() {
		t.Fatalf("progress did not rotate with the earliest rescan: %+v", cursor)
	}
	q.add(objectLeaseWakeHint{"objects/first", now.Add(1700 * time.Millisecond)})
	q.active, q.ready, q.started = cursor, q.ready[:len(q.ready)-1], alreadyStartedWakePage(now.Add(4*time.Second))
	q.finish(objectLeaseWakeResult{})
	if cursor.after != "" || !cursor.rescanAt.IsZero() || !cursor.unservedAt.Equal(now.Add(1700*time.Millisecond)) {
		t.Fatalf("rescan did not reset to the start: %+v", cursor)
	}
}

func alreadyStartedWakePage(at time.Time) *objectLeaseWakeStart {
	start := &objectLeaseWakeStart{done: make(chan struct{}), at: at}
	close(start.done)
	return start
}
