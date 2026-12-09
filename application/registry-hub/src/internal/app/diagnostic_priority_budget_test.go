package app

import (
	"context"
	"testing"
	"time"

	"registry-hub/internal/diagnostics"
	"registry-hub/internal/inventory"
	"registry-hub/internal/workqueue"
)

func TestDiagnosticPriorityEventsSurviveAnExhaustedBudget(t *testing.T) {
	s := newStagedAcceptanceFixture(t, 1<<20).service
	s.ctx = t.Context()
	s.diagnosticEvents = make(chan diagnostics.Event, 1)
	s.diagnosticEvents <- diagnostics.Event{Result: "pending"}
	s.cfg.Diagnostics.EventBatchDailyCount = 1
	s.cfg.Diagnostics.EventBatchDailyCriticalCount = 1

	ctx := context.Background()
	now := time.Now().UTC()
	date := diagnostics.EventBatchDate(diagnostics.Event{OccurredAt: now})
	batchLog := diagnostics.BatchLog{Store: s.store, Policy: s.diagnosticBatchPolicy()}
	if _, err := batchLog.Append(ctx, []diagnostics.Event{{ID: "budgeted", OccurredAt: now, Result: "done"}}, true); err != nil {
		t.Fatal(err)
	}
	failure := diagnostics.Event{ID: "failure", OccurredAt: now, Result: "failed"}
	source := workqueue.Key("notify", "budget-priority")
	if err := s.collectDiagnosticOutboxVersion(ctx, source, "v1", []diagnostics.Event{failure}); err != nil {
		t.Fatal(err)
	}
	if err := s.flushDiagnosticPendingPartition(ctx, date, true); err != nil {
		t.Fatal(err)
	}
	receipt, _, err := inventory.Read[eventCollectionReceipt](ctx, s.store, diagnostics.Prefix+"collected/"+diagnostics.ID(source)+".json")
	if err != nil || len(receipt.Dispositions) != 1 || receipt.Dispositions[0].Disposition != "archived" {
		t.Fatalf("failure receipt = %+v, err = %v", receipt, err)
	}

	s.emitDiagnosticEvent(diagnostics.Event{ID: "warning", OccurredAt: now, Result: "warning", Responsibility: "unknown", TimeoutScope: "unknown", AttemptLayer: "process_observation"})
	warning := diagnostics.Event{ID: "warning", OccurredAt: now, Result: "warning", Responsibility: "unknown", TimeoutScope: "unknown", AttemptLayer: "process_observation"}
	batch, err := diagnostics.PrepareEventBatch([]diagnostics.Event{warning}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.Head(ctx, diagnostics.EventBatchKey(date, batch.ID)); err != nil {
		t.Fatalf("warning not persisted immediately: %v", err)
	}
	if n := s.diagnosticEventsDropped.Load(); n != 0 {
		t.Fatalf("dropped %d priority events", n)
	}

	// An empty recovery sweep must not create capacity gaps even with a full quota.
	if err := s.flushDueDiagnosticBatches(ctx, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	budget, err := batchLog.Summary(ctx, date)
	if err != nil || budget.DailyBatches != 1 || budget.RejectedBatches != 0 {
		t.Fatalf("budget = %+v, err = %v", budget, err)
	}
}
