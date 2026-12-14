package app

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	dto "github.com/prometheus/client_model/go"

	"registry-hub/internal/diagnostics"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
)

func TestDiagnosticRetentionWriterLeaseRetryPreservesIdentity(t *testing.T) {
	for _, scenario := range []string{"reclaims after storage recovery", "preserves retry identity after HEAD failure", "protects newer released lease after HEAD", "retires retry after reacquire", "protects reacquire during delete"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testDiagnosticRetentionWriterLeaseRetry(t, newFilesystemStore(t), scenario, false) })
		})
	}
}

func testDiagnosticRetentionWriterLeaseRetry(t *testing.T, base storage.Store, scenario string, postgres bool) {
	t.Helper()
	const kind = "diagnostic_retention_event_batch_writer_leases"
	const prefix = "leases/diagnostics/event-batch-writer/"
	ctx := t.Context()
	name := diagnosticPartitionLeaseKey(time.Now().UTC().AddDate(0, 0, -1).Format("20060102"))
	fault := &diagnosticRetentionLeaseDeleteStore{Store: base, key: "leases/" + name}
	var logs bytes.Buffer
	s := newDiagnosticWriterLeaseRetentionService(ctx, fault, &logs, "initial")
	manager := lease.NewManager(s.store)
	writer, err := manager.Acquire(ctx, name, "initial-writer", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Release(ctx, writer); err != nil {
		t.Fatal(err)
	}
	before, err := s.store.Head(ctx, writer.Key)
	if err != nil {
		t.Fatal(err)
	}
	listed, _, err := storage.Scan(ctx, s.store, prefix, "", 1)
	if err != nil || len(listed) != 1 || sourceEntryIdentity(listed[0]) != sourceEntryIdentity(before) || (listed[0].Version != "") != postgres {
		t.Fatalf("unexpected listing identity: listed=%+v head=%+v err=%v", listed, before, err)
	}
	leader, err := manager.Acquire(ctx, "background/source/"+kind, s.instanceID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err := s.loadSourceSweepState(ctx, leader, kind)
	if err != nil {
		t.Fatal(err)
	}
	fault.fail = true
	var lastSave time.Time
	scanStarted := time.Now()
	if err := s.runSourceScanTurn(ctx, leader, kind, prefix, &checkpoint, s.cleanupDiagnosticRetentionEntry, nil, &lastSave); err != nil {
		t.Fatal(err)
	}
	after, version, err := inventory.Read[lease.Lease](ctx, s.store, writer.Key)
	if err != nil || version != before.Version || after.FencingToken != writer.FencingToken {
		t.Fatalf("scan changed writer lease: version %s -> %s, fence %d -> %d, err=%v", before.Version, version, writer.FencingToken, after.FencingToken, err)
	}
	assertDiagnosticRetentionLeaseFailure(t, s, &logs, kind, writer.Key)
	if err := manager.Release(ctx, leader); err != nil {
		t.Fatal(err)
	}

	// Reload the checkpoint and retry on a fresh leader with the same durable store.
	s = newDiagnosticWriterLeaseRetentionService(ctx, fault, &logs, "takeover")
	manager = lease.NewManager(s.store)
	leader, err = manager.Acquire(ctx, "background/source/"+kind, s.instanceID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err = s.loadSourceSweepState(ctx, leader, kind)
	if err != nil || checkpoint.Status.Counts["failed"] != 1 || checkpoint.Status.ErrorEntity != writer.Key || checkpoint.Status.LastError == nil {
		t.Fatalf("checkpoint did not retain scan failure: status=%+v err=%v", checkpoint.Status, err)
	}
	if !slices.ContainsFunc(checkpoint.DiagnosticOutbox, func(event diagnostics.Event) bool {
		return event.Stage == "source_entity" && event.Result == "failed" && event.Retryable && event.ErrorClass == "storage_unavailable"
	}) {
		t.Fatalf("checkpoint has no durable scan failure event: %+v", checkpoint.DiagnosticOutbox)
	}
	identity := sourceEntryIdentity(before)
	id := sourceRetryID(kind, sourceRetryPartition(kind, writer.Key), writer.Key, identity)
	recordKey := sourceRetryRecordKey(kind, id)
	retry, retryVersion, err := inventory.Read[sourceSweepRetry](ctx, s.store, recordKey)
	if err != nil || retry.SourceKey != writer.Key || retry.SourceVersion != identity || retry.State != "pending" || retry.Attempts != 1 || retry.ErrorClass != "storage_unavailable" ||
		retry.NextAttemptAt.Before(scanStarted.Add(2*time.Second)) || retry.NextAttemptAt.After(retry.CreatedAt.Add(2500*time.Millisecond)) {
		t.Fatalf("wrong durable retry: %+v scan started=%v err=%v", retry, scanStarted, err)
	}
	dueKey := sourceRetryDueKey(kind, retry.NextAttemptAt, id, retry.Revision)
	due, dueVersion, err := inventory.Read[sourceSweepRetryDue](ctx, s.store, dueKey)
	if err != nil || due.RetryID != id || due.Revision != retry.Revision || !due.DueAt.Equal(retry.NextAttemptAt) {
		t.Fatalf("wrong durable due index: %+v err=%v", due, err)
	}
	var dispatch sourceRetryDispatchState
	// Only the synctest run can guarantee dispatch is exercised before the deadline.
	if !postgres {
		if processed, err := s.dispatchDueSourceSweepRetry(ctx, leader, kind, &checkpoint, s.cleanupDiagnosticRetentionEntry); err != nil || processed || fault.deletes != 1 {
			t.Fatalf("retry ran early: processed=%t deletes=%d err=%v", processed, fault.deletes, err)
		}
	}

	var current lease.Lease
	acquire := func() {
		current, err = manager.Acquire(ctx, name, "new-writer", time.Minute)
		if err != nil || current.FencingToken <= writer.FencingToken {
			t.Fatalf("writer reacquire: lease=%+v err=%v", current, err)
		}
	}
	fault.fail = false
	if scenario == "retires retry after reacquire" {
		acquire()
	} else if scenario == "protects reacquire during delete" {
		fault.beforeDelete = acquire
	}
	time.Sleep(time.Until(retry.NextAttemptAt))
	if scenario == "preserves retry identity after HEAD failure" {
		assertDiagnosticWriterLeaseHeadRetry(t, s, fault, &logs, leader, kind, &checkpoint, before, due.DueAt, &dispatch, postgres)
		for key, want := range map[string]string{recordKey: retryVersion, dueKey: dueVersion} {
			entry, err := s.store.Head(ctx, key)
			if err != nil || entry.Version != want {
				t.Fatalf("HEAD failure rewrote durable retry state at %q: %+v, %v", key, entry, err)
			}
		}
		time.Sleep(time.Until(dispatch.after))
	}
	var newerReleasedVersion string
	if scenario == "protects newer released lease after HEAD" {
		fault.afterHead = func() {
			acquire()
			if err := manager.Release(ctx, current); err != nil {
				t.Fatal(err)
			}
			entry, err := s.store.Head(ctx, writer.Key)
			if err != nil {
				t.Fatal(err)
			}
			newerReleasedVersion = entry.Version
		}
	}
	processed, err := s.dispatchScheduledSourceRetry(ctx, leader, kind, &checkpoint, s.cleanupDiagnosticRetentionEntry, due.DueAt, false, &dispatch)
	if err != nil || !processed {
		t.Fatalf("due retry failed: processed=%t err=%v", processed, err)
	}
	for _, key := range []string{recordKey, dueKey} {
		if _, err := s.store.Head(ctx, key); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("completed retry left %q behind: %v", key, err)
		}
	}
	if scenario == "reclaims after storage recovery" || scenario == "preserves retry identity after HEAD failure" {
		if _, err := s.store.Head(ctx, writer.Key); !errors.Is(err, storage.ErrNotFound) || checkpoint.Status.Counts["deleted"] != 1 || fault.deletes != 2 || fault.lastVersion != before.Version {
			t.Fatalf("retry did not delete original lease: version=%s deletes=%d counts=%v err=%v", fault.lastVersion, fault.deletes, checkpoint.Status.Counts, err)
		}
		return
	}
	if scenario == "protects newer released lease after HEAD" {
		entry, err := s.store.Head(ctx, writer.Key)
		if newerReleasedVersion == "" || err != nil || entry.Version != newerReleasedVersion || fault.deletes != 1 {
			t.Fatalf("retry touched a newer released version: want %q, got %q (deletes=%d, err=%v)", newerReleasedVersion, entry.Version, fault.deletes, err)
		}
		return
	}
	if err := manager.Validate(ctx, current); err != nil {
		t.Fatalf("old retry invalidated new writer: %v", err)
	}
	wantDeletes := 1
	if scenario == "protects reacquire during delete" {
		wantDeletes = 2
	}
	if err := manager.Validate(ctx, writer); !errors.Is(err, lease.ErrLost) || checkpoint.Status.Counts["deleted"] != 0 || fault.deletes != wantDeletes || fault.lastVersion != before.Version {
		t.Fatalf("retry did not preserve fencing: old holder err=%v version=%s deletes=%d counts=%v", err, fault.lastVersion, fault.deletes, checkpoint.Status.Counts)
	}
}

func assertDiagnosticRetentionLeaseFailure(t *testing.T, s *Service, logs *bytes.Buffer, kind, key string) {
	t.Helper()
	counter := &dto.Metric{}
	if err := s.metrics.storageOps.WithLabelValues("delete_if_match", "unavailable").Write(counter); err != nil || counter.GetCounter().GetValue() != 1 {
		t.Fatalf("failed conditional delete metric=%v err=%v", counter, err)
	}
	if !bytes.Contains(logs.Bytes(), []byte(`msg="storage operation failed" operation=delete_if_match error_class=unavailable`)) || !bytes.Contains(logs.Bytes(), []byte(`work_kind=`+kind+` event=entity_failed error_class=unavailable`)) {
		t.Fatalf("missing store or scan warning: %s", logs)
	}
	select {
	case event := <-s.diagnosticEvents:
		if event.WorkKind != kind || event.Stage != "entity_failed" || event.ErrorClass != "storage_unavailable" {
			t.Fatalf("unexpected scan diagnostic for %q: %+v", key, event)
		}
	default:
		t.Fatalf("no scan diagnostic for %q", key)
	}
}
