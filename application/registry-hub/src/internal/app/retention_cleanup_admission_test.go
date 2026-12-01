package app

import (
	"context"
	"registry-hub/internal/lease"
	"registry-hub/internal/scheduler"
	"testing"
	"testing/synctest"
	"time"
)

func TestRetentionCleanupQueuesWithoutLeaseIOOrTimeoutEvents(t *testing.T) {
	store := newDeadlineLeaseStore(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		queue := scheduler.New(2, 1, false)
		s := &Service{backgroundScheduler: queue}
		a, _ := queue.Acquire(ctx, scheduler.Request{})
		defer a()
		b, _ := queue.Acquire(ctx, scheduler.Request{})
		defer b()
		results := make(chan error, 2)
		for _, kind := range []string{"diagnostic_retention_events", historyCleanupWorkKind} {
			go func() {
				_, _, release, err := s.acquireBackgroundLease(ctx, kind, lease.NewManager(store), kind, "test", time.Minute)
				if err == nil {
					err = release()
				}
				results <- err
			}()
			synctest.Wait()
		}
		time.Sleep(16 * time.Second)
		synctest.Wait()
		if store.calls.Load() != 0 || queue.Status(scheduler.Cleanup).Pending != 2 {
			t.Fatal("cleanup missed the shared queue or started storage work before admission")
		}
		a()
		for range 2 {
			if err := <-results; err != nil {
				t.Fatalf("queued cleanup did not acquire its lease: %v", err)
			}
		}
		if queue.Status(scheduler.Cleanup).Running != 0 {
			t.Fatal("cleanup capacity did not return after the lease operations")
		}
	})
}

func TestCleanupQueueAlertReportsTransitionsWithCooldown(t *testing.T) {
	start := time.Date(2026, 11, 30, 7, 0, 0, 0, time.UTC)
	var alert cleanupQueueAlert
	for _, step := range []struct {
		at, age time.Duration
		result  string
	}{
		{0, time.Second, ""},
		{time.Minute, time.Minute, "deferred"},
		{2 * time.Minute, 2 * time.Minute, ""},
		{3 * time.Minute, 0, "recovered"},
		{4 * time.Minute, time.Minute, ""},
		{6 * time.Minute, 3 * time.Minute, "deferred"},
	} {
		event, ok := alert.observe(start.Add(step.at), step.age)
		if event.Result != step.result || ok != (step.result != "") {
			t.Fatalf("alert at %s: result=%q emitted=%t, want %q", step.at, event.Result, ok, step.result)
		}
	}
}

func TestRetentionCleanupAdmissionSerializesCleanupKinds(t *testing.T) {
	service := &Service{backgroundScheduler: scheduler.New(2, 1, false)}
	firstRelease, admitted := service.backgroundKindBudget(context.Background(), "diagnostic_retention_events")
	if !admitted {
		t.Fatal("first retention cleanup was not admitted")
	}
	ordinaryRelease, admitted := service.backgroundKindBudget(context.Background(), "source_tasks")
	if !admitted {
		firstRelease()
		t.Fatal("ordinary background work could not share capacity with cleanup")
	}

	blocked, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if _, admitted := service.backgroundKindBudget(blocked, "receipt_cleanup"); admitted {
		ordinaryRelease()
		firstRelease()
		t.Fatal("second retention cleanup was admitted concurrently")
	}

	ordinaryRelease()
	firstRelease()
	manualRelease, admitted := service.backgroundKindBudget(context.Background(), historyCleanupWorkKind)
	if !admitted {
		t.Fatal("manual history cleanup was not admitted after the previous cleanup released its slot")
	}
	manualRelease()
}

func TestRetentionCleanupAdmissionReleasesSlotWhenBackgroundCapacityYields(t *testing.T) {
	service := &Service{backgroundScheduler: scheduler.New(1, 1, false)}
	ordinaryRelease, admitted := service.backgroundKindBudget(context.Background(), "source_tasks")
	if !admitted {
		t.Fatal("ordinary background work was not admitted")
	}

	blocked, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	_, admitted = service.backgroundKindBudget(blocked, "receipt_cleanup")
	cancel()
	ordinaryRelease()
	if admitted {
		t.Fatal("cleanup was admitted after its background admission deadline")
	}

	release, admitted := service.backgroundKindBudget(context.Background(), "diagnostic_retention_events")
	if !admitted {
		t.Fatal("cleanup slot was not released after background capacity yielded")
	}
	release()
}

func TestWorkerViewsOmitRemovedDiagnosticRetentionAlias(t *testing.T) {
	service := &Service{}
	views := service.workerViews(backgroundStatus{Maintenance: map[string]backgroundScanStatus{}})
	seen := map[string]bool{}
	for _, view := range views {
		seen[view.ID] = true
		if scheduledCleanupKind(view.ID) && (view.AdmissionPool != "cleanup" || view.AdmissionCapacity != 1 ||
			view.SharedConcurrency != 2 || view.AdmissionBudgetSeconds != 0) {
			t.Fatalf("incorrect cleanup admission metadata for %q: %+v", view.ID, view)
		}
	}
	if seen["diagnostic_retention"] {
		t.Fatal("removed aggregate diagnostic_retention worker is still advertised")
	}
	for _, kind := range []string{"diagnostic_retention_events", "diagnostic_retention_event_batches"} {
		if !seen[kind] {
			t.Fatalf("active retention worker %q is missing", kind)
		}
	}
}
