package app

import (
	"context"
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

func TestObjectLeaseWakeEntryTimeoutPreservesLinkAndProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s, manager, _ := newTerminalDemandFixture(t)
		s.metrics = newMetrics()
		const resource = "objects/slow-entry"
		writer := lease.NewManager(s.store)
		holder, err := writer.Acquire(ctx, resource, "test", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		waiters := []tasks.Task{createObjectLeaseWaiter(t, manager, "slow-a", resource), createObjectLeaseWaiter(t, manager, "slow-b", resource)}
		slices.SortFunc(waiters, func(a, b tasks.Task) int { return strings.Compare(objectLeaseWaitKey(a), objectLeaseWaitKey(b)) })
		for _, waiter := range waiters {
			if err := s.registerObjectLeaseWait(ctx, waiter); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Release(ctx, holder); err != nil {
			t.Fatal(err)
		}
		slowKey := objectLeaseWaitKey(waiters[0])
		original := s.store
		s.store = blockingWakeEntry{Store: original, key: slowKey}
		page := objectLeaseWakePage{prefix: objectLeaseResourcePrefix(resource)}
		outer, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		result := s.pollObjectLeaseWakes(outer, objectLeaseWakeDirected, page, s.scanObjectLeaseWakePage)
		cancel()
		if !result.deferred || result.after != "" {
			t.Fatalf("outer cancellation advanced the cursor: %+v", result)
		}
		result = s.pollObjectLeaseWakes(ctx, objectLeaseWakeDirected, page, s.scanObjectLeaseWakePage)
		if result.deferred || result.after != "" {
			t.Fatalf("single timed-out entry prevented page traversal: %+v", result)
		}
		assertObjectLeaseTaskStatus(t, manager, waiters[0].ID, tasks.WaitingDeps)
		assertObjectLeaseTaskStatus(t, manager, waiters[1].ID, tasks.Pending)
		if _, err := original.Head(ctx, slowKey); err != nil {
			t.Fatalf("timed-out link was lost: %v", err)
		}
		if got := wakeMetricCount(t, s.metrics.backgroundProgress.wakeEvents.WithLabelValues(objectLeaseWakeDirected, "entry_error")); got != 2 {
			t.Fatalf("entry errors = %g, want 2 including the outer deadline", got)
		}
		s.store = original
		s.pollObjectLeaseWakes(ctx, objectLeaseWakeFallback, objectLeaseWakePage{prefix: objectLeaseWaitPrefix}, s.scanObjectLeaseWakePage)
		assertObjectLeaseTaskStatus(t, manager, waiters[0].ID, tasks.Pending)
		if _, err := original.Head(ctx, slowKey); err != storage.ErrNotFound {
			t.Fatalf("fallback did not reclaim the link: %v", err)
		}
	})
}

type blockingWakeEntry struct {
	storage.Store
	key string
}

func (s blockingWakeEntry) Get(ctx context.Context, key string) (storage.Object, error) {
	if key == s.key {
		<-ctx.Done()
		return storage.Object{}, ctx.Err()
	}
	return s.Store.Get(ctx, key)
}

func TestObjectLeaseWakeLoopUsesHintTimestampForRescanAndLatency(t *testing.T) {
	for _, late := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			var workers sync.WaitGroup
			defer func() { cancel(); workers.Wait() }()
			s := &Service{metrics: newMetrics(), objectLeaseWakes: make(chan objectLeaseWakeHint, objectLeaseWakeLimit)}
			resume := make(chan struct{})
			var scans int
			workers.Go(func() {
				s.runObjectLeaseWakeLoop(ctx, nil, func(unit context.Context, _, _ string) (string, bool) {
					scans++
					select {
					case <-resume:
					case <-unit.Done():
					}
					return "", false
				})
			})
			now := time.Now()
			const resource = "objects/same"
			s.objectLeaseWakes <- objectLeaseWakeHint{resource, now.Add(-time.Second)}
			synctest.Wait()
			if scans != 1 {
				t.Fatalf("initial scans = %d, want 1", scans)
			}
			time.Sleep(100 * time.Millisecond)
			duplicate := now.Add(-2 * time.Second)
			if late {
				duplicate = time.Now()
			}
			s.objectLeaseWakes <- objectLeaseWakeHint{resource, duplicate}
			close(resume)
			synctest.Wait()
			wantScans, wantLatency := 1, 2.0
			if late {
				wantScans, wantLatency = 2, 1
			}
			h := metricValue(t, s.metrics.backgroundProgress.hintLatency).GetHistogram()
			if scans != wantScans || h.GetSampleCount() != uint64(wantScans) || h.GetSampleSum() != wantLatency {
				t.Fatalf("late=%v scans=%d, hint latency samples=%d, sum=%g", late, scans, h.GetSampleCount(), h.GetSampleSum())
			}
		})
	}
}
