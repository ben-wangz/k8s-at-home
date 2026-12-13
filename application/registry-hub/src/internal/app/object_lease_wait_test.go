package app

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
	"registry-hub/internal/tasks"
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
			s.objectLeaseWakes = make(chan string, 1)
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
					if released != resource {
						t.Fatalf("signal targeted %q", released)
					}
					other.pollObjectLeaseWakes(ctx, objectLeaseResourcePrefix(released), "")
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
				other.pollObjectLeaseWakes(ctx, objectLeaseWaitPrefix, "")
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

func TestDirectedObjectLeaseWakeContinuesAfterDeniedAdmissionAndAcrossPages(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	store, err := dbstate.Open(ctx, "sqlite", filepath.Join(t.TempDir(), "state.db"), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	gate, err := newWriteGate(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := tasks.NewManager(store, 1, 128, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	s := &Service{store: store, tasks: manager, gate: gate, objectLeaseWakes: make(chan string, 2)}
	s.backgroundSlots = make(chan struct{}, 1)
	s.backgroundSlots <- struct{}{}
	writer := lease.NewManager(s.store)
	resource := "objects/many-waiters"
	otherResource := "objects/small-wait"
	largeLease, err := writer.Acquire(ctx, resource, "writer", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	otherLease, err := writer.Acquire(ctx, otherResource, "writer", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var waiters []tasks.Task
	for i := 0; i < 70; i++ {
		task := createObjectLeaseWaiter(t, manager, fmt.Sprintf("large-%d", i), resource)
		if err := s.registerObjectLeaseWait(ctx, task); err != nil {
			t.Fatal(err)
		}
		waiters = append(waiters, task)
	}
	small := createObjectLeaseWaiter(t, manager, "small", otherResource)
	if err := s.registerObjectLeaseWait(ctx, small); err != nil {
		t.Fatal(err)
	}
	for _, held := range []lease.Lease{largeLease, otherLease} {
		if err := writer.Release(ctx, held); err != nil {
			t.Fatal(err)
		}
	}
	firstDeferred := make(chan bool, 1)
	opened, done := make(chan struct{}), make(chan struct{})
	finished := make(chan string, 2)
	go func() {
		defer close(done)
		first := true
		s.runObjectLeaseWakeLoop(ctx, time.Hour, func(ctx context.Context, prefix, after string) (string, bool) {
			next, deferred := s.pollObjectLeaseWakes(ctx, prefix, after)
			if first {
				first = false
				firstDeferred <- deferred
				select {
				case <-ctx.Done():
				case <-opened:
				}
			}
			if next == "" && !deferred {
				finished <- prefix
			}
			return next, deferred
		})
	}()
	defer func() { cancel(); <-done }()
	s.signalObjectLeaseRelease(resource)
	select {
	case deferred := <-firstDeferred:
		if !deferred {
			t.Fatal("expected the first release scan to fail admission")
		}
	case <-ctx.Done():
		t.Fatal("no directed admission result")
	}
	assertObjectLeaseTaskStatus(t, manager, waiters[0].ID, tasks.WaitingDeps)
	s.signalObjectLeaseRelease(otherResource)
	<-s.backgroundSlots
	close(opened)
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case prefix := <-finished:
			if len(seen) == 0 && prefix != objectLeaseResourcePrefix(otherResource) {
				t.Fatal("the small resource waited for every page of the large resource")
			}
			seen[prefix] = true
		case <-ctx.Done():
			t.Fatal("directed scans did not finish without fallback or a second release")
		}
	}
	for _, task := range append(waiters, small) {
		assertObjectLeaseTaskStatus(t, manager, task.ID, tasks.Pending)
	}
}
