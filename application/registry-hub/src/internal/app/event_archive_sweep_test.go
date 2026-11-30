package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/diagnostics"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
)

func TestEventArchiveSweepResumesAcrossRequestBudgets(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	f.service.cfg.Diagnostics.EventCompactionEnabled = true
	now := time.Now().UTC()
	at := now.Truncate(24 * time.Hour).Add(-23 * time.Hour)
	date := at.Format("20060102")
	for i := range 50 {
		putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{ID: fmt.Sprint(i), OccurredAt: at}})
	}
	archiveAt := now.Add(2 * time.Hour)
	kind := "diagnostic_retention_event_batches"
	sweep := func(at time.Time) {
		t.Helper()
		var checkpoint sourceSweepCheckpoint
		for range 30 {
			unit, cancel := context.WithTimeout(withHistoryCleanupRequestBudget(ctx, historyCleanupStorageRequests), historyCleanupRangeBudget)
			f.service.sourceSweepBatch(unit, kind, diagnostics.BatchPrefix, &checkpoint, func(ctx context.Context, entry storage.Entry, p *sourceSweepCheckpoint) error {
				return f.service.cleanupDiagnosticEventBatch(ctx, entry, p, at)
			})
			cancel()
			if checkpoint.Cursor.Done {
				return
			}
			data, err := json.Marshal(checkpoint)
			if err != nil {
				t.Fatal(err)
			}
			checkpoint = sourceSweepCheckpoint{}
			if err := json.Unmarshal(data, &checkpoint); err != nil {
				t.Fatal(err)
			}
		}
		t.Fatalf("archive sweep stalled after processing %d entries", checkpoint.Cursor.Entities)
	}
	sweep(archiveAt)
	manifest, _, err := diagnostics.ReadEventArchiveManifest(ctx, f.service.store, date)
	if err != nil || len(manifest.Batches) != 50 || len(manifest.Archives) >= 50 {
		t.Fatalf("archive has %d batches and %d generations: %v", len(manifest.Batches), len(manifest.Archives), err)
	}
	sweep(archiveAt.Add(diagnostics.EventArchiveBatchGrace + time.Minute))
	entries, _, err := storage.Scan(ctx, f.service.store, diagnostics.BatchPrefix+date+"/", "", 1)
	if err != nil || len(entries) != 0 {
		t.Fatalf("source batches remain after sweep: %v %v", entries, err)
	}
}

func TestEventArchiveSweepKeepsOverflowBatchesPhysicalAtManifestCapacity(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	f.service.cfg.Diagnostics.EventCompactionEnabled = true
	now := time.Now().UTC()
	at := now.Truncate(24 * time.Hour).Add(-23 * time.Hour)
	date := at.Format("20060102")
	for _, id := range []string{"first-source", "second-source"} {
		putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{ID: id, OccurredAt: at}})
	}
	entries, _, err := storage.Scan(ctx, f.service.store, diagnostics.BatchPrefix+date+"/", "", 2)
	if err != nil || len(entries) != 2 {
		t.Fatalf("physical batches = %+v, %v", entries, err)
	}
	const limit = 4096
	manifest := diagnostics.EventArchiveManifest{
		SchemaVersion: 1, Date: date, Batches: make(map[string]diagnostics.EventArchiveLocation, limit),
	}
	for i := range limit - 1 {
		manifest.Batches[fmt.Sprintf("%064x", i)] = diagnostics.EventArchiveLocation{
			Deleted: true, SourceVersion: "previous", SourceModTime: at.UnixNano(), SourceSize: 1, ArchivedAt: now,
		}
	}
	if _, err := diagnostics.PutEventArchiveManifest(ctx, f.service.store, manifest, ""); err != nil {
		t.Fatal(err)
	}
	archiveAt := now.Add(2 * time.Hour)
	checkpoint := &sourceSweepCheckpoint{Cursor: inventory.Cursor{Entries: entries}}
	if err := f.service.cleanupDiagnosticEventBatch(ctx, entries[0], checkpoint, archiveAt); err != nil {
		t.Fatalf("compact into the last available slot: %v", err)
	}
	manifest, version, err := diagnostics.ReadEventArchiveManifest(ctx, f.service.store, date)
	if err != nil || len(manifest.Batches) != limit || len(manifest.Archives) != 1 || checkpoint.Status.Counts["compacted_batches"] != 1 {
		t.Fatalf("manifest after filling last slot: batches=%d archives=%d counts=%v err=%v",
			len(manifest.Batches), len(manifest.Archives), checkpoint.Status.Counts, err)
	}
	checkpoint.Cursor.Advance()
	for range 2 {
		if err := f.service.cleanupDiagnosticEventBatch(ctx, entries[1], checkpoint, archiveAt.Add(time.Hour)); err != nil {
			t.Fatalf("skip overflow batch: %v", err)
		}
	}
	archiveEntries, next, err := storage.Scan(ctx, f.service.store, diagnostics.EventArchiveObjectPrefix(date), "", 2)
	if err != nil || len(archiveEntries) != 1 || next != "" || checkpoint.Status.Counts["skipped"] != 2 {
		t.Fatalf("overflow sweep created unexpected work: archives=%+v counts=%v err=%v", archiveEntries, checkpoint.Status.Counts, err)
	}
	if current, err := f.service.store.Head(ctx, diagnostics.EventArchiveManifestKey(date)); err != nil || current.Version != version {
		t.Fatalf("overflow sweep changed manifest: %+v, %v", current, err)
	}
	if _, deleted, err := diagnostics.ReclaimArchivedEventBatchEntry(ctx, f.service.store, date, entries[0], archiveAt.Add(time.Hour)); err != nil || !deleted {
		t.Fatalf("reclaim compressed source = %t, %v", deleted, err)
	}
	var page eventPage
	cursor := diagnosticCursor{Phase: 1, BatchMode: 1}
	if err := f.service.appendArchivedDiagnosticBatchPage(ctx, &page, nil, time.Time{}, time.Time{}, &cursor, 3); err != nil || len(page.Items) != 2 || cursor.Phase != 2 {
		t.Fatalf("combined physical and archive reads: items=%+v cursor=%+v err=%v", page.Items, cursor, err)
	}
}

func TestEventArchiveCompactionPreservesDateLeaseReleaseBudget(t *testing.T) {
	ctx := context.Background()
	f := newStagedAcceptanceFixture(t, 1<<20)
	s := f.service
	s.cfg.Diagnostics.EventCompactionEnabled = true
	s.cfg.Diagnostics.EventArchiveMaxBytes = int64(diagnostics.BatchMaxBytes + 1024)
	now := time.Now().UTC()
	at := now.Truncate(24 * time.Hour).Add(-23 * time.Hour)
	date := at.Format("20060102")
	for i := range diagnostics.EventArchiveBatchesPerCommit {
		putAppEventBatch(t, ctx, s.store, []diagnostics.Event{{
			ID: fmt.Sprint(i), OccurredAt: at, Reason: strings.Repeat("a", 40<<10),
		}})
	}
	entries, _, err := storage.Scan(ctx, s.store, diagnostics.BatchPrefix+date+"/", "", 32)
	if err != nil || len(entries) != diagnostics.EventArchiveBatchesPerCommit {
		t.Fatalf("sources = %d, %v", len(entries), err)
	}
	archivePrefix := diagnostics.EventArchiveObjectPrefix(date)
	fault := &eventArchiveWriteConfirmationFault{Store: s.store, prefix: archivePrefix}
	s.store = fault
	manager := lease.NewManager(s.store)
	holder, err := manager.Acquire(ctx, "test/event-archive-sweep", "owner", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	sweep := inventory.WithWriteGuard(ctx, func(check context.Context) error { return manager.Validate(check, holder) })
	archiveAt := now.Add(2 * time.Hour)
	run := func(spent int) error {
		t.Helper()
		unit := withHistoryCleanupRequestBudget(sweep, historyCleanupStorageRequests)
		for range spent {
			if err := consumeHistoryCleanupStorageRequest(unit); err != nil {
				t.Fatal(err)
			}
		}
		checkpoint := &sourceSweepCheckpoint{Cursor: inventory.Cursor{Entries: entries}}
		return s.cleanupDiagnosticEventBatch(unit, entries[0], checkpoint, archiveAt)
	}
	if err := run(17); !errors.Is(err, errHistoryCleanupRequestBudget) || fault.writes != 0 {
		t.Fatalf("compaction started without enough requests: writes=%d, %v", fault.writes, err)
	}
	fault.fail = true
	if err := run(9); !errors.Is(err, errHistoryCleanupRequestBudget) || fault.writes == 0 {
		t.Fatalf("compaction did not reach the injected readback costs: writes=%d, %v", fault.writes, err)
	}
	if _, _, err := diagnostics.ReadEventArchiveManifest(ctx, s.store, date); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("failed compaction published a manifest: %v", err)
	}
	if err := diagnostics.WithEventDayLease(ctx, s.store, date, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("cannot reacquire date lease after request exhaustion: %v", err)
	}
	fault.fail = false
	if err := run(0); err != nil {
		t.Fatalf("retry compaction with a fresh budget: %v", err)
	}
	manifest, _, err := diagnostics.ReadEventArchiveManifest(ctx, s.store, date)
	if err != nil || len(manifest.Batches) != len(entries) || len(manifest.Archives) != len(entries) {
		t.Fatalf("retried compaction manifest = %+v, %v", manifest, err)
	}
}

type eventArchiveWriteConfirmationFault struct {
	storage.Store
	prefix string
	fail   bool
	writes int
}

func (s *eventArchiveWriteConfirmationFault) Put(ctx context.Context, key string, body io.Reader, size int64, options storage.PutOptions) (storage.Entry, error) {
	entry, err := s.Store.Put(ctx, key, body, size, options)
	if err == nil && strings.HasPrefix(key, s.prefix) {
		s.writes++
		if s.fail {
			return entry, storage.ErrUnknownCommit
		}
	}
	return entry, err
}

func TestEventArchiveExpiryPreservesLatePhysicalBatchAndYoungArchive(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour).Add(-4 * 24 * time.Hour)
	batch := putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{ID: "compacted", OccurredAt: day.Add(time.Hour)}})
	if count, err := diagnostics.CompactEventBatches(ctx, f.service.store, batch.Date, diagnostics.EventArchiveDefaultMaxBytes, 7*24*time.Hour, now.Add(2*time.Hour)); err != nil || count != 1 {
		t.Fatalf("compacted %d batches: %v", count, err)
	}
	late := putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{ID: "late", OccurredAt: day.Add(2 * time.Hour)}})
	key := diagnostics.EventBatchKey(late.Date, late.ID)
	entry, err := f.service.store.Head(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	f.service.cfg.Diagnostics.EventRetention = 48 * time.Hour
	expiresAt := now.Add(3 * time.Hour)
	if expired, err := diagnostics.ExpireEventArchiveDate(ctx, f.service.store, batch.Date, 48*time.Hour, expiresAt); err != nil || expired {
		t.Fatalf("expiry with a young archive = %t, %v", expired, err)
	}
	if err := f.service.cleanupDiagnosticEventBatch(ctx, entry, &sourceSweepCheckpoint{}, expiresAt); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.store.Head(ctx, key); err != nil {
		t.Fatalf("late batch was deleted before its object retention elapsed: %v", err)
	}
	if _, found, err := diagnostics.ReadArchivedEventBatch(ctx, f.service.store, batch.Date, batch.ID); err != nil || !found {
		t.Fatalf("young archive was retired: found=%t error=%v", found, err)
	}
}
