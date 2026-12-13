package app

import (
	"context"
	"testing"
	"time"

	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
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
