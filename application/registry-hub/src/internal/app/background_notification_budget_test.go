package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/workqueue"
)

func TestNotificationRepairBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *Service, workqueue.Queue, lease.Lease)
	}{
		{"lookup_finish_first", testRepairAfterFinish},
		{"continuous_work_and_reservation", testRepairWithBusyHandler},
		{"soft_limit_and_error_backoff", testRepairSoftTime},
		{"cancel_and_takeover", testRepairCancelAndTakeover},
		{"resume_failed_checkpoint", testRepairResumesFailedCheckpoint},
		{"replay_partial_commit", testRepairReplayPartialCommit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				s, q, holder := notificationLeaderFixture(t, dir)
				s.metrics = newMetrics()
				tc.run(t, s, q, holder)
			})
		})
	}
}

func testRepairAfterFinish(t *testing.T, s *Service, q workqueue.Queue, holder lease.Lease) {
	job := enqueueRepairTestJob(t, q, "selected")
	handler := make(chan struct{}, 1)
	finish := make(chan struct{})
	checked := make(chan error, 1)
	s.store = &repairBudgetTestStore{Store: s.store, scan: func(ctx context.Context) error {
		_, err := q.Store.Head(ctx, workqueue.ReceiptKey("notify", job.ID))
		checked <- err
		return nil
	}}
	stop := startNotificationTestLeader(t, s, holder, func(ctx context.Context, _ *workqueue.Job) (any, bool, error) {
		handler <- struct{}{}
		select {
		case <-finish:
			return nil, true, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	})
	defer stop()
	select {
	case err := <-checked:
		t.Fatalf("repair preceded handler (receipt check %v)", err)
	case <-handler:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	synctest.Wait()
	close(finish)
	select {
	case err := <-checked:
		if err != nil {
			t.Fatalf("repair preceded durable finish or used a canceled context: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("repair did not run after finish")
	}
	stop()
	assertNotifyPermitsReleased(t, s)
}

func testRepairWithBusyHandler(t *testing.T, s *Service, q workqueue.Queue, holder lease.Lease) {
	var jobs []workqueue.Job
	for i := range 40 {
		jobs = append(jobs, enqueueRepairTestJob(t, q, fmt.Sprint(i)))
	}
	missing := jobs[0]
	removeRepairTestIndex(t, q, missing.ID)
	var scans []time.Time
	var handled int
	s.store = &repairBudgetTestStore{Store: s.store, scan: func(_ context.Context) error {
		if handled < 2 {
			t.Errorf("reservation ran after %d handlers, want at least two skips", handled)
		}
		scans = append(scans, time.Now())
		return nil
	}}
	stop := startNotificationTestLeader(t, s, holder, func(ctx context.Context, job *workqueue.Job) (any, bool, error) {
		handled++
		if handled <= 2 {
			<-ctx.Done() // Finish persists retry under its own context and exhausts this unit.
			return nil, false, ctx.Err()
		}
		return nil, true, nil
	})
	defer stop()
	time.Sleep(40 * time.Second)
	stop()
	if len(scans) == 0 || handled < len(jobs) || repairBudgetEvents(t, s, "slice_skipped") < 2 || repairBudgetEvents(t, s, "index_recovered") != 1 {
		t.Fatalf("repair, retry or drain stalled: scans=%v handlers=%d skips=%g repairs=%g", scans, handled, repairBudgetEvents(t, s, "slice_skipped"), repairBudgetEvents(t, s, "index_recovered"))
	}
	saved, err := q.Read(t.Context(), "notify", missing.ID)
	if err != nil || saved.State != "done" || saved.Fence == 0 {
		t.Fatalf("missing-index job not durably repaired and processed: %+v %v", saved, err)
	}
	assertNotifyPermitsReleased(t, s)
}

func testRepairSoftTime(t *testing.T, s *Service, q workqueue.Queue, _ lease.Lease) {
	for i := range 20 {
		enqueueRepairTestJob(t, q, fmt.Sprint(i))
	}
	wrapped := &repairBudgetTestStore{Store: s.store, read: func(ctx context.Context, _ string) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(60 * time.Millisecond):
			return nil
		}
	}}
	s.store, q.Store = wrapped, wrapped
	ctx := t.Context()
	status, cursor := workqueue.NewStatus(time.Now()), inventory.Cursor{}
	var budget notificationRepairBudget
	if err := budget.run(ctx, ctx, s, q, &cursor, &status); err != nil || cursor.Entities != 2 {
		t.Fatalf("100ms soft boundary: entries=%d err=%v", cursor.Entities, err)
	}
	if err := budget.run(ctx, ctx, s, q, &cursor, &status); err != nil || cursor.Entities != 2 {
		t.Fatalf("repair ran before 500ms interval: entries=%d err=%v", cursor.Entities, err)
	}
	time.Sleep(time.Second) // Lateness never accumulates a second slice of credit.
	wrapped.read = func(ctx context.Context, _ string) error { <-ctx.Done(); return ctx.Err() }
	budget.skipped = notificationRepairMaxSkips
	if !budget.reserve(time.Now()) {
		t.Fatal("due repair debt did not reserve the turn")
	}
	if err := budget.run(ctx, ctx, s, q, &cursor, &status); !errors.Is(err, context.DeadlineExceeded) || cursor.Entities != 2 || !budget.retryEntry {
		t.Fatalf("ordinary timeout did not retain one retry: entries=%d err=%v", cursor.Entities, err)
	}
	if budget.skipped != notificationRepairMaxSkips || !budget.due.Equal(time.Now().Add(time.Second)) {
		t.Fatal("failed slice cleared debt or bypassed backoff")
	}
	time.Sleep(time.Second)
	if budget.reserve(time.Now()) {
		t.Fatal("failed reservation did not give lookup its next turn")
	}
	if !budget.reserve(time.Now()) {
		t.Fatal("extended retry did not reserve a later turn")
	}
	start := time.Now()
	if err := budget.run(ctx, ctx, s, q, &cursor, &status); !errors.Is(err, context.DeadlineExceeded) || cursor.Entities != 3 || budget.retryEntry || time.Since(start) != notificationRepairRetryTime {
		t.Fatalf("permanently stalled entry pinned the cursor or exceeded its retry budget: entries=%d err=%v", cursor.Entities, err)
	}
	if budget.skipped != notificationRepairMaxSkips || !budget.due.Equal(time.Now().Add(time.Second)) {
		t.Fatal("failed retry cleared debt or bypassed backoff")
	}
	time.Sleep(time.Second)
	if budget.reserve(time.Now()) {
		t.Fatal("failed retry did not give lookup its next turn")
	}
	wrapped.read = nil
	if err := budget.run(ctx, ctx, s, q, &cursor, &status); err != nil || cursor.Entities != 19 || budget.skipped != 0 {
		t.Fatalf("bounded slice did not resume with 16 entries: entries=%d err=%v", cursor.Entities, err)
	}
	time.Sleep(notificationRepairInterval)
	if err := budget.run(ctx, ctx, s, q, &cursor, &status); err != nil || !cursor.Done || histogramSamples(t, s.metrics.backgroundProgress.repairDuration, "failed") != 1 || histogramSamples(t, s.metrics.backgroundProgress.repairDuration, "complete") != 0 {
		t.Fatalf("incomplete/error traversal reported success or did not finish: entries=%d err=%v", cursor.Entities, err)
	}
}
