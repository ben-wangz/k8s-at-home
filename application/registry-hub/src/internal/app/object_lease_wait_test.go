package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/tasks"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func TestObjectLeaseWaitRepeatsAfterRegistrationAndRestart(t *testing.T) {
	for _, mode := range []string{"released-before-registration", "directed-release", "missed-signal", "expired", "closed-gate"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s, manager, _ := newTerminalDemandFixture(t)
			otherGate, err := newWriteGate(ctx, s.store)
			if err != nil {
				t.Fatal(err)
			}
			other := &Service{store: s.store, tasks: manager, gate: otherGate, workerStates: map[string]workerStatus{}}
			s.objectLeaseWakes = make(chan objectLeaseWakeHint, 1)
			observed := newObservedStore(s.store, newMetrics(), nil)
			observed.objectLeaseReleased = s.signalObjectLeaseRelease
			writer := lease.NewManager(observed)
			resource := "objects/test-resource"
			ttl := time.Minute
			if mode == "expired" {
				ttl = -time.Second
			}
			object, err := writer.Acquire(ctx, resource, "writer", ttl)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-s.objectLeaseWakes:
				t.Fatal("acquiring a lease signaled release")
			default:
			}
			task := createObjectLeaseWaiter(t, manager, "waiter", resource)
			untouched := createObjectLeaseWaiter(t, manager, "other", "objects/unrelated")
			if mode == "released-before-registration" {
				if err := writer.Release(ctx, object); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "closed-gate" {
				s.gate.mu.Lock()
				s.gate.exclusive = true
				s.gate.mu.Unlock()
			}
			if err := s.registerObjectLeaseWait(ctx, task); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "released-before-registration", "expired":
			case "directed-release":
				assertObjectLeaseTaskStatus(t, manager, task.ID, tasks.WaitingDeps)
				if err := writer.Release(ctx, object); err != nil {
					t.Fatal(err)
				}
				select {
				case released := <-s.objectLeaseWakes:
					if released.resource != resource {
						t.Fatalf("signal targeted %q", released.resource)
					}
					other.scanObjectLeaseWakePage(ctx, objectLeaseResourcePrefix(released.resource), "")
				default:
					t.Fatal("missing release signal")
				}
			case "missed-signal", "closed-gate":
				if err := lease.NewManager(s.store).Release(ctx, object); err != nil {
					t.Fatal(err)
				}
				if mode == "closed-gate" {
					if err := s.pollObjectLeaseWait(ctx, objectLeaseWaitKey(task)); err != nil {
						t.Fatal(err)
					}
					assertObjectLeaseTaskStatus(t, manager, task.ID, tasks.WaitingDeps)
				}
				other.scanObjectLeaseWakePage(ctx, objectLeaseWaitPrefix, "")
			}
			assertObjectLeaseTaskStatus(t, manager, task.ID, tasks.Pending)
			assertObjectLeaseTaskStatus(t, manager, untouched.ID, tasks.WaitingDeps)
			if _, err := s.store.Head(ctx, objectLeaseWaitKey(task)); err != storage.ErrNotFound {
				t.Fatalf("completed wait link still exists: %v", err)
			}
		})
	}
}

func createObjectLeaseWaiter(t *testing.T, manager *tasks.Manager, suffix, resource string) tasks.Task {
	t.Helper()
	ctx := context.Background()
	task := newDemandRootTask(t, ctx, manager, suffix)
	holder, err := manager.Leases().Acquire(ctx, "tasks/"+task.ID, "test-wait", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Leases().Release(ctx, holder)
	task.Status, task.WaitReason, task.WaitResourceKey = tasks.WaitingDeps, "object_lease_pending", resource
	if err := manager.SaveProgress(ctx, &task, holder); err != nil {
		t.Fatal(err)
	}
	return task
}

func assertObjectLeaseTaskStatus(t *testing.T, manager *tasks.Manager, id string, want tasks.State) {
	t.Helper()
	task, err := manager.Get(context.Background(), id)
	if err != nil || task.Status != want {
		t.Fatalf("task status = %s (%v), want %s", task.Status, err, want)
	}
}

func TestObjectLeaseWakeFallbackRecoversOverflowAndReacquiredLease(t *testing.T) {
	ctx := t.Context()
	s, manager, _ := newTerminalDemandFixture(t)
	s.metrics = newMetrics()
	s.objectLeaseWakes = make(chan objectLeaseWakeHint, objectLeaseWakeLimit)
	writer := lease.NewManager(s.store)
	resource := "objects/reacquired"
	first, err := writer.Acquire(ctx, resource, "expired", -time.Second)
	if err != nil {
		t.Fatal(err)
	}
	current, err := writer.Acquire(ctx, resource, "current", time.Minute)
	if err != nil || current.FencingToken <= first.FencingToken {
		t.Fatalf("reacquire failed: %v", err)
	}
	task := createObjectLeaseWaiter(t, manager, "overflow", resource)
	if err := s.registerObjectLeaseWait(ctx, task); err != nil {
		t.Fatal(err)
	}
	for i := range objectLeaseWakeLimit {
		s.signalObjectLeaseRelease(fmt.Sprintf("objects/fill-%d", i))
	}
	s.signalObjectLeaseRelease(resource)
	if count := wakeMetricCount(t, s.metrics.backgroundProgress.wakeHints.WithLabelValues("dropped_ingress")); count != 1 {
		t.Fatalf("overflow hint count = %g, want 1", count)
	}
	// A new process starts with no volatile hints or cursor.
	peer := &Service{store: s.store, tasks: manager, gate: s.gate, metrics: s.metrics}
	page := objectLeaseWakePage{prefix: objectLeaseWaitPrefix}
	peer.pollObjectLeaseWakes(ctx, objectLeaseWakeFallback, page, peer.scanObjectLeaseWakePage)
	assertObjectLeaseTaskStatus(t, manager, task.ID, tasks.WaitingDeps)
	if _, err := s.store.Head(ctx, objectLeaseWaitKey(task)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Release(ctx, current); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		peer.pollObjectLeaseWakes(ctx, objectLeaseWakeFallback, page, peer.scanObjectLeaseWakePage)
	}
	assertObjectLeaseTaskStatus(t, manager, task.ID, tasks.Pending)
	if _, err := s.store.Head(ctx, objectLeaseWaitKey(task)); err != storage.ErrNotFound {
		t.Fatalf("completed link still exists: %v", err)
	}
	for event, want := range map[string]float64{"page_attempted": 3, "page_completed": 3, "transitioned": 1, "deferred": 1} {
		if got := wakeMetricCount(t, s.metrics.backgroundProgress.wakeEvents.WithLabelValues(objectLeaseWakeFallback, event)); got != want {
			t.Errorf("%s = %g, want %g", event, got, want)
		}
	}
}

func wakeMetricCount(t *testing.T, counter prometheus.Counter) float64 {
	t.Helper()
	var metric dto.Metric
	if err := counter.Write(&metric); err != nil {
		t.Fatal(err)
	}
	return metric.GetCounter().GetValue()
}
