package app

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/tasks"
)

func TestObjectLeaseWakeFallbackRetriesSlowLinksFairly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var workers sync.WaitGroup
		defer func() { cancel(); workers.Wait() }()
		s, manager, _ := newTerminalDemandFixture(t)
		s.metrics = newMetrics()
		s.objectLeaseWakes = make(chan objectLeaseWakeHint, objectLeaseWakeLimit)
		s.backgroundSlots = make(chan struct{}, 1)
		const resource = "objects/fallback-slow"
		writer := lease.NewManager(s.store)
		holder, err := writer.Acquire(ctx, resource, "test", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		var waiters []tasks.Task
		for _, suffix := range []string{"a", "b", "c"} {
			waiter := createObjectLeaseWaiter(t, manager, suffix, resource)
			if err := s.registerObjectLeaseWait(ctx, waiter); err != nil {
				t.Fatal(err)
			}
			waiters = append(waiters, waiter)
		}
		slices.SortFunc(waiters, func(a, b tasks.Task) int { return strings.Compare(objectLeaseWaitKey(a), objectLeaseWaitKey(b)) })
		if err := writer.Release(ctx, holder); err != nil {
			t.Fatal(err)
		}
		stalledKey, slowKey := objectLeaseWaitKey(waiters[0]), objectLeaseWaitKey(waiters[1])
		original := s.store
		wrapped := &slowWakeLinkStore{Store: original, stalledKey: stalledKey, slowKey: slowKey}
		s.store = wrapped
		ticks := make(chan time.Time)
		workers.Go(func() { s.runObjectLeaseWakeLoop(ctx, ticks, s.scanObjectLeaseWakePage) })
		start := time.Now()
		ticks <- start
		time.Sleep(1100 * time.Millisecond)
		synctest.Wait()
		assertObjectLeaseTaskStatus(t, manager, waiters[0].ID, tasks.WaitingDeps)
		assertObjectLeaseTaskStatus(t, manager, waiters[1].ID, tasks.WaitingDeps)
		assertObjectLeaseTaskStatus(t, manager, waiters[2].ID, tasks.Pending)
		for _, key := range []string{stalledKey, slowKey} {
			if _, err := original.Head(ctx, key); err != nil {
				t.Fatalf("ordinary timeout lost durable link: %v", err)
			}
		}
		time.Sleep(time.Until(start.Add(5 * time.Second)))
		ticks <- time.Now()
		time.Sleep(2100 * time.Millisecond)
		synctest.Wait()
		if len(wrapped.stalledDurations) != 2 || wrapped.stalledDurations[0] != 500*time.Millisecond || wrapped.stalledDurations[1] != 2*time.Second {
			t.Fatalf("permanent stall did not release the retry permit by its deadline: %v", wrapped.stalledDurations)
		}
		time.Sleep(time.Until(start.Add(10 * time.Second)))
		ticks <- time.Now()
		time.Sleep(700 * time.Millisecond)
		synctest.Wait()
		assertObjectLeaseTaskStatus(t, manager, waiters[0].ID, tasks.WaitingDeps)
		assertObjectLeaseTaskStatus(t, manager, waiters[1].ID, tasks.Pending)
		if _, err := original.Head(ctx, slowKey); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("the 650ms attempt did not delete the current link: %v", err)
		}
		if _, err := original.Head(ctx, stalledKey); err != nil {
			t.Fatalf("the stalled link was not recoverable after retry: %v", err)
		}
		if got := wakeMetricCount(t, s.metrics.backgroundProgress.wakeEvents.WithLabelValues(objectLeaseWakeFallback, "entry_retry")); got != 2 {
			t.Fatalf("retry attempts = %g, want 2", got)
		}
		cancel()
		workers.Wait()
		if s.objectLeasePageRunning.Load() || len(s.backgroundSlots) != 0 {
			t.Fatal("fallback leaked a page guard or background slot")
		}
	})
}

func TestObjectLeaseWakeFallbackAdvancesAfterSlowList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var workers sync.WaitGroup
		defer func() { cancel(); workers.Wait() }()
		s, manager, _ := newTerminalDemandFixture(t)
		s.objectLeaseWakes = make(chan objectLeaseWakeHint, objectLeaseWakeLimit)
		s.backgroundSlots = make(chan struct{}, 1)
		const resource = "objects/fallback-slow-list"
		writer := lease.NewManager(s.store)
		holder, err := writer.Acquire(ctx, resource, "test", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		var waiters []tasks.Task
		for _, suffix := range []string{"a", "b", "c"} {
			waiter := createObjectLeaseWaiter(t, manager, suffix, resource)
			if err := s.registerObjectLeaseWait(ctx, waiter); err != nil {
				t.Fatal(err)
			}
			waiters = append(waiters, waiter)
		}
		slices.SortFunc(waiters, func(a, b tasks.Task) int { return strings.Compare(objectLeaseWaitKey(a), objectLeaseWaitKey(b)) })
		if err := writer.Release(ctx, holder); err != nil {
			t.Fatal(err)
		}
		blocked, slow := objectLeaseWaitKey(waiters[0]), objectLeaseWaitKey(waiters[1])
		wrapped := &slowWakeLinkStore{Store: s.store, stalledKey: blocked, slowKey: slow, listDelay: 1600 * time.Millisecond}
		s.store = wrapped
		ticks := make(chan time.Time)
		workers.Go(func() { s.runObjectLeaseWakeLoop(ctx, ticks, s.scanObjectLeaseWakePage) })
		for range 6 {
			ticks <- time.Now()
			time.Sleep(5 * time.Second)
		}
		synctest.Wait()
		assertObjectLeaseTaskStatus(t, manager, waiters[2].ID, tasks.Pending)
		assertObjectLeaseTaskStatus(t, manager, waiters[1].ID, tasks.Pending)
		assertObjectLeaseTaskStatus(t, manager, waiters[0].ID, tasks.WaitingDeps)
		if _, err := wrapped.Store.Head(ctx, blocked); err != nil {
			t.Fatalf("blocked link is no longer durable: %v", err)
		}
		if len(wrapped.stalledDurations) < 2 || !slices.Equal(wrapped.stalledDurations[:2], []time.Duration{400 * time.Millisecond, 2 * time.Second}) {
			t.Fatalf("first attempt and retry ran for %v", wrapped.stalledDurations)
		}
		cancel()
		workers.Wait()
		if s.objectLeasePageRunning.Load() || len(s.backgroundSlots) != 0 {
			t.Fatal("fallback leaked a page guard or background slot")
		}
	})
}

type slowWakeLinkStore struct {
	storage.Store
	stalledKey, slowKey string
	stalledDurations    []time.Duration
	listDelay           time.Duration
}

func (s *slowWakeLinkStore) Get(ctx context.Context, key string) (storage.Object, error) {
	switch key {
	case s.stalledKey:
		start := time.Now()
		<-ctx.Done()
		s.stalledDurations = append(s.stalledDurations, time.Since(start))
		return storage.Object{}, ctx.Err()
	case s.slowKey:
		if err := waitForSlowWakeStorage(ctx, 325*time.Millisecond); err != nil {
			return storage.Object{}, err
		}
		object, err := s.Store.Get(ctx, key)
		if err == nil {
			object.Body = &slowWakeLinkBody{ReadCloser: object.Body, ctx: ctx}
		}
		return object, err
	default:
		return s.Store.Get(ctx, key)
	}
}

// Preserve native keyset pagination on stores that implement it.
func (s *slowWakeLinkStore) ListAfter(ctx context.Context, prefix, after string, limit int) ([]storage.Entry, error) {
	if prefix == objectLeaseWaitPrefix && s.listDelay != 0 {
		if err := waitForSlowWakeStorage(ctx, s.listDelay); err != nil {
			return nil, err
		}
	}
	return storage.ScanAfter(ctx, s.Store, prefix, after, limit)
}

type slowWakeLinkBody struct {
	io.ReadCloser
	ctx  context.Context
	read bool
}

func (b *slowWakeLinkBody) Read(p []byte) (int, error) {
	if !b.read {
		b.read = true
		if err := waitForSlowWakeStorage(b.ctx, 325*time.Millisecond); err != nil {
			return 0, err
		}
	}
	return b.ReadCloser.Read(p)
}

func waitForSlowWakeStorage(ctx context.Context, delay time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}
