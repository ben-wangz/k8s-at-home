package app

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/tasks"
)

func TestObjectLeaseWakeFallbackKeepsCursorOnInterruption(t *testing.T) {
	for _, mode := range []string{"cancel", "parent_deadline", "recovery", "list_error"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _, _ := newTerminalDemandFixture(t)
				s.backgroundSlots = make(chan struct{}, 1)
				const before = objectLeaseWaitPrefix + "a"
				key := before + "b"
				store := &interruptedObjectWakeStore{Store: s.store, key: key}
				s.store = store
				parent, cancel := context.WithCancel(t.Context())
				defer cancel()
				switch mode {
				case "cancel":
					store.read = func(context.Context) error { cancel(); return context.Canceled }
				case "parent_deadline":
					var deadlineCancel context.CancelFunc
					parent, deadlineCancel = context.WithTimeout(parent, 100*time.Millisecond)
					defer deadlineCancel()
					store.read = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
				case "recovery":
					store.read = func(context.Context) error { s.recoveryStarting.Store(true); return storage.ErrUnavailable }
				case "list_error":
					store.listErr = storage.ErrUnavailable
				}
				var retries objectLeaseWakeRetries
				page := objectLeaseWakePage{prefix: objectLeaseWaitPrefix, after: before}
				run := func(ctx context.Context) objectLeaseWakeResult {
					return s.pollObjectLeaseWakes(context.WithValue(ctx, objectLeaseWakeRetriesKey{}, &retries), objectLeaseWakeFallback, page, s.scanObjectLeaseWakePage)
				}
				if got := run(parent); got.after != before || !got.deferred || retries.n != 0 {
					t.Fatalf("interruption changed cursor or retry state: result=%+v retries=%d", got, retries.n)
				}
				if mode == "list_error" && store.reads != 0 || mode != "list_error" && store.reads != 1 {
					t.Fatalf("unexpected attempted reads during %s: %d", mode, store.reads)
				}
				s.recoveryStarting.Store(false)
				store.listErr, store.read = nil, nil
				if got := run(t.Context()); got.after != "" || got.deferred || store.lastAfter != before {
					t.Fatalf("fallback did not finish from preserved cursor: %+v lastAfter=%q", got, store.lastAfter)
				}
				if s.objectLeasePageRunning.Load() || len(s.backgroundSlots) != 0 {
					t.Fatal("fallback leaked its permit")
				}
			})
		})
	}
}

func TestObjectLeaseWakeFallbackRechecksUnknownLinkDelete(t *testing.T) {
	s, manager, _ := newTerminalDemandFixture(t)
	s.metrics = newMetrics()
	const resource = "objects/fallback-unknown-delete"
	leases := lease.NewManager(s.store)
	holder, err := leases.Acquire(t.Context(), resource, "test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	waiter := createObjectLeaseWaiter(t, manager, "unknown-delete", resource)
	if err := s.registerObjectLeaseWait(t.Context(), waiter); err != nil {
		t.Fatal(err)
	}
	if err := leases.Release(t.Context(), holder); err != nil {
		t.Fatal(err)
	}
	key := objectLeaseWaitKey(waiter)
	store := &interruptedObjectWakeStore{Store: s.store, key: key, unknownDelete: true}
	s.store = store
	var retries objectLeaseWakeRetries
	ctx := context.WithValue(t.Context(), objectLeaseWakeRetriesKey{}, &retries)
	page := objectLeaseWakePage{prefix: objectLeaseWaitPrefix}
	s.pollObjectLeaseWakes(ctx, objectLeaseWakeFallback, page, s.scanObjectLeaseWakePage)
	if retries.n != 1 || retries.keys[0] != key {
		t.Fatalf("uncertain delete did not schedule a fresh durable read: %+v", retries)
	}
	s.pollObjectLeaseWakes(ctx, objectLeaseWakeFallback, page, s.scanObjectLeaseWakePage)
	if retries.n != 0 || store.reads != 2 || store.deletes != 1 {
		t.Fatalf("attempts after uncertain delete: retries=%d reads=%d deletes=%d", retries.n, store.reads, store.deletes)
	}
	assertObjectLeaseTaskStatus(t, manager, waiter.ID, tasks.Pending)
	if _, err := store.Store.Head(t.Context(), key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("committed link deletion not observed: %v", err)
	}
	if got := wakeMetricCount(t, s.metrics.backgroundProgress.wakeEvents.WithLabelValues(objectLeaseWakeFallback, "transitioned")); got != 1 {
		t.Fatalf("got %g task transitions, want one", got)
	}
}

type interruptedObjectWakeStore struct {
	storage.Store
	key, lastAfter string
	listErr        error
	read           func(context.Context) error
	reads, deletes int
	unknownDelete  bool
}

func (s *interruptedObjectWakeStore) ListAfter(ctx context.Context, prefix, after string, limit int) ([]storage.Entry, error) {
	s.lastAfter = after
	if s.listErr != nil {
		return nil, s.listErr
	}
	if !s.unknownDelete {
		return []storage.Entry{{Key: s.key}}, nil
	}
	return storage.ScanAfter(ctx, s.Store, prefix, after, limit)
}

func (s *interruptedObjectWakeStore) Get(ctx context.Context, key string) (storage.Object, error) {
	if key == s.key {
		s.reads++
		if s.read != nil {
			return storage.Object{}, s.read(ctx)
		}
	}
	return s.Store.Get(ctx, key)
}

func (s *interruptedObjectWakeStore) DeleteIfMatch(ctx context.Context, key, version string) error {
	err := s.Store.DeleteIfMatch(ctx, key, version)
	if key == s.key && s.unknownDelete {
		s.deletes++
		if err == nil {
			return storage.ErrUnknownCommit
		}
	}
	return err
}
