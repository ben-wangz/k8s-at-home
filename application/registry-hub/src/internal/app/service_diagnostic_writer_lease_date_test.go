package app

import (
	"bytes"
	"context"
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

const writerLeaseRetentionKind = "diagnostic_retention_event_batch_writer_leases"
const writerLeaseRetentionPrefix = "leases/diagnostics/event-batch-writer/"

func TestDiagnosticRetentionWriterLeaseWaitsForUTCDayEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		now := time.Now().UTC()
		midnight := now.Truncate(24 * time.Hour).Add(24 * time.Hour)
		time.Sleep(time.Until(midnight.Add(-time.Second)))
		s, fault, entry := newReleasedWriterLease(t, newFilesystemStore(t), now)
		fault.fail = true
		p, leader := scanDiagnosticWriterLeases(t, s)
		if p.Status.Counts["skipped"] != 1 || p.Status.Counts["failed"] != 0 || fault.deletes != 0 {
			t.Fatalf("open UTC day entered cleanup: counts=%v deletes=%d", p.Status.Counts, fault.deletes)
		}
		id := sourceRetryID(writerLeaseRetentionKind, "default", entry.Key, sourceEntryIdentity(entry))
		if _, err := s.store.Head(ctx, sourceRetryRecordKey(writerLeaseRetentionKind, id)); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("open UTC day left a retry: %v", err)
		}
		if current, err := s.store.Head(ctx, entry.Key); err != nil || current.Version != entry.Version {
			t.Fatalf("open UTC day changed the lease: entry=%+v err=%v", current, err)
		}

		if err := lease.NewManager(s.store).Release(ctx, leader); err != nil {
			t.Fatal(err)
		}
		fault.fail = false
		time.Sleep(time.Until(midnight))
		p, _ = scanDiagnosticWriterLeases(t, s)
		if _, err := s.store.Head(ctx, entry.Key); !errors.Is(err, storage.ErrNotFound) || p.Status.Counts["deleted"] != 1 || fault.deletes != 1 || fault.lastVersion != entry.Version {
			t.Fatalf("completed UTC day was not reclaimed: counts=%v deletes=%d version=%q err=%v", p.Status.Counts, fault.deletes, fault.lastVersion, err)
		}
	})
}

func TestDiagnosticRetentionWriterLeaseFailureArchiveDoesNotInvalidateRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { testDiagnosticWriterLeaseFailureArchive(t, newFilesystemStore(t)) })
}

func testDiagnosticWriterLeaseFailureArchive(t *testing.T, base storage.Store) {
	t.Helper()
	ctx := t.Context()
	s, fault, original := newReleasedWriterLease(t, base, time.Now().UTC().AddDate(0, 0, -1))
	fault.fail = true
	p, leader := scanDiagnosticWriterLeases(t, s)
	retryID := sourceRetryID(writerLeaseRetentionKind, "default", original.Key, sourceEntryIdentity(original))
	retryKey := sourceRetryRecordKey(writerLeaseRetentionKind, retryID)
	retry, retryVersion, err := inventory.Read[sourceSweepRetry](ctx, s.store, retryKey)
	if err != nil || retry.State != "pending" || retry.SourceVersion != sourceEntryIdentity(original) || fault.deletes != 1 {
		t.Fatalf("scan failed to queue exact retry: retry=%+v deletes=%d err=%v", retry, fault.deletes, err)
	}

	archiveDiagnosticWriterLeaseFailure(t, s, original)
	if after, err := s.store.Head(ctx, retryKey); err != nil || after.Version != retryVersion {
		t.Fatalf("archiving changed retry: entry=%+v err=%v", after, err)
	}

	fault.fail = false
	time.Sleep(time.Until(retry.NextAttemptAt))
	var dispatch sourceRetryDispatchState
	processed, err := s.dispatchScheduledSourceRetry(ctx, leader, writerLeaseRetentionKind, &p, s.cleanupDiagnosticRetentionEntry, retry.NextAttemptAt, false, &dispatch)
	if err != nil || !processed || p.Status.Counts["deleted"] != 1 || fault.deletes != 2 || fault.lastVersion != original.Version {
		t.Fatalf("archived failure did not retry same version: processed=%t counts=%v deletes=%d version=%q err=%v", processed, p.Status.Counts, fault.deletes, fault.lastVersion, err)
	}
	for _, key := range []string{original.Key, retryKey, sourceRetryDueKey(retry.Kind, retry.NextAttemptAt, retry.ID, retry.Revision)} {
		if _, err := s.store.Head(ctx, key); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("successful retry left %q behind: %v", key, err)
		}
	}
}

func archiveDiagnosticWriterLeaseFailure(t *testing.T, s *Service, original storage.Entry) {
	t.Helper()
	ctx := t.Context()
	source := sourceSweepKey(writerLeaseRetentionKind)
	p, version, err := inventory.Read[sourceSweepCheckpoint](ctx, s.store, source)
	failureIndex := slices.IndexFunc(p.DiagnosticOutbox, func(event diagnostics.Event) bool {
		return event.Stage == "source_entity" && event.Result == "failed" && event.ErrorClass == "storage_unavailable"
	})
	if err != nil || failureIndex < 0 {
		t.Fatalf("checkpoint missing durable scan failure: outbox=%+v err=%v", p.DiagnosticOutbox, err)
	}
	failure := p.DiagnosticOutbox[failureIndex]
	date := diagnostics.EventBatchDate(failure)
	if "leases/"+diagnosticPartitionLeaseKey(date) == original.Key {
		t.Fatal("archive and past-day cleanup target the same partition")
	}
	if err := s.collectDiagnosticOutboxVersion(ctx, source, version, p.DiagnosticOutbox); err != nil {
		t.Fatal(err)
	}
	if err := s.flushDiagnosticPendingPartition(ctx, date, true); err != nil {
		t.Fatal(err)
	}
	receiptKey := diagnostics.Prefix + "collected/" + diagnostics.ID(source) + ".json"
	receipt, _, err := inventory.Read[eventCollectionReceipt](ctx, s.store, receiptKey)
	if err != nil || !diagnosticOutboxSettled(source, version, p.DiagnosticOutbox, receipt) {
		t.Fatalf("scan failure outbox was not settled: receipt=%+v err=%v", receipt, err)
	}
	batches, _, err := storage.Scan(ctx, s.store, diagnostics.BatchPrefix+date+"/", "", 10)
	if err != nil || len(batches) != 1 {
		t.Fatalf("expected one durable archive batch: batches=%+v err=%v", batches, err)
	}
	batch, _, err := inventory.Read[diagnostics.EventBatch](ctx, s.store, batches[0].Key)
	if err != nil || !slices.ContainsFunc(batch.Events, func(event diagnostics.Event) bool { return event.ID == failure.ID }) {
		t.Fatalf("durable batch missing original failure: batch=%+v err=%v", batch, err)
	}
	if current, err := s.store.Head(ctx, original.Key); err != nil || current.Version != original.Version {
		t.Fatalf("archive invalidated cleanup target: entry=%+v err=%v", current, err)
	}
}

func scanDiagnosticWriterLeases(t *testing.T, s *Service) (sourceSweepCheckpoint, lease.Lease) {
	t.Helper()
	ctx := t.Context()
	manager := lease.NewManager(s.store)
	leader, err := manager.Acquire(ctx, "background/source/"+writerLeaseRetentionKind, s.instanceID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.loadSourceSweepState(ctx, leader, writerLeaseRetentionKind)
	if err != nil {
		t.Fatal(err)
	}
	var saved time.Time
	if err := s.runSourceScanTurn(ctx, leader, writerLeaseRetentionKind, writerLeaseRetentionPrefix, &p, s.cleanupDiagnosticRetentionEntry, nil, &saved); err != nil {
		t.Fatal(err)
	}
	return p, leader
}

func TestDiagnosticRetentionWriterLeaseGuardUsesDiagnosticContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		deadline, _ := ctx.Deadline()
		fault := &diagnosticWriterLeaseGuardFaultStore{Store: newFilesystemStore(t)}
		var logs bytes.Buffer
		s := newDiagnosticWriterLeaseRetentionService(ctx, fault, &logs, "guard")
		manager := lease.NewManager(s.store)
		writer := releaseDiagnosticWriter(t, manager, time.Now().UTC().AddDate(0, 0, -1))
		before, err := s.store.Head(ctx, writer.Key)
		if err != nil {
			t.Fatal(err)
		}
		leader, err := manager.Acquire(ctx, "background/source/"+writerLeaseRetentionKind, s.instanceID, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		fault.failGet = leader.Key
		calls := 0
		guarded := inventory.WithWriteGuard(ctx, func(check context.Context) error {
			calls++
			marked, _ := check.Value(diagnosticWriteKey{}).(bool)
			if got, _ := check.Deadline(); !marked || !got.Equal(deadline) || check.Done() != ctx.Done() {
				t.Errorf("guard lost its diagnostic mark, deadline, or cancellation: marked=%t deadline=%s", marked, got)
			}
			return manager.Validate(check, leader)
		})
		var p sourceSweepCheckpoint
		cleanupErr := s.cleanupDiagnosticRetentionEntry(guarded, before, &p)
		after, err := s.store.Head(ctx, writer.Key)
		if err != nil || after.Version != before.Version || !errors.Is(cleanupErr, storage.ErrUnavailable) || calls != 1 || fault.failGet != "" {
			t.Fatalf("guard failure changed target: before=%q after=%q calls=%d pending=%q cleanup=%v HEAD=%v", before.Version, after.Version, calls, fault.failGet, cleanupErr, err)
		}
		counter := &dto.Metric{}
		if err := s.metrics.storageOps.WithLabelValues("get", "unavailable").Write(counter); err != nil || counter.GetCounter().GetValue() != 1 || !bytes.Contains(logs.Bytes(), []byte(`msg="storage operation failed" operation=get error_class=unavailable`)) {
			t.Fatalf("guard error not visible: metric=%v logs=%s err=%v", counter, &logs, err)
		}
		entries, _, err := storage.Scan(ctx, s.store, diagnostics.BatchPrefix, "", 10)
		if err != nil || len(entries) != 0 {
			t.Fatalf("guard failure synchronously wrote diagnostics: entries=%v err=%v", entries, err)
		}
	})
}

type diagnosticWriterLeaseGuardFaultStore struct {
	storage.Store
	failGet string
}

func (s *diagnosticWriterLeaseGuardFaultStore) Get(ctx context.Context, key string) (storage.Object, error) {
	if key == s.failGet {
		s.failGet = ""
		return storage.Object{}, storage.ErrUnavailable
	}
	return s.Store.Get(ctx, key)
}
