package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/auth"
	"registry-hub/internal/config"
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

type vanishingEventBatchStore struct {
	storage.Store
	key string
}

func (s *vanishingEventBatchStore) Get(ctx context.Context, key string) (storage.Object, error) {
	if key == s.key {
		s.key = ""
		if err := s.Store.Delete(ctx, key); err != nil {
			return storage.Object{}, err
		}
	}
	return s.Store.Get(ctx, key)
}

func TestEventArchivePaginationKeepsSurvivingBatchesAfterConcurrentDelete(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	now := time.Now().UTC()
	var batches []diagnostics.EventBatch
	for i := range 4 {
		batches = append(batches, putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{ID: fmt.Sprint(i), OccurredAt: now}}))
	}
	sort.Slice(batches, func(i, j int) bool { return batches[i].ID < batches[j].ID })
	f.service.store = &vanishingEventBatchStore{Store: f.service.store, key: diagnostics.EventBatchKey(batches[1].Date, batches[1].ID)}
	var page eventPage
	cursor := diagnosticCursor{Phase: 1, BatchMode: 1}
	if err := f.service.appendArchivedDiagnosticBatchPage(ctx, &page, nil, time.Time{}, time.Time{}, &cursor, 4); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 3 || page.Items[1].ID != batches[2].Events[0].ID || cursor.Phase != 2 {
		t.Fatalf("concurrent delete skipped a surviving batch: %+v, cursor %+v", page.Items, cursor)
	}
}

func TestEventsIssueLegacyCursorUntilCompactionIsEnabled(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	f.service.cfg.AdminAuth = config.Auth{Basic: []config.Credential{{Username: "observer", Password: "secret", Permissions: []string{auth.Observe}}}}
	now := time.Now().UTC()
	batch := putAppEventBatch(t, context.Background(), f.service.store, []diagnostics.Event{
		{ID: "first", OccurredAt: now}, {ID: "second", OccurredAt: now},
	})
	const query = "/api/v1/events?limit=1"
	for _, enabled := range []bool{false, true} {
		f.service.cfg.Diagnostics.EventCompactionEnabled = enabled
		response := diagnosticGet(t, f.service, query)
		var page eventPage
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil || page.NextToken == "" {
			t.Fatalf("event page: status=%d body=%s", response.Code, response.Body)
		}
		var cursor diagnosticCursor
		if err := f.service.decodeDiagnosticToken(page.NextToken, query, &cursor); err != nil {
			t.Fatal(err)
		}
		if enabled && (cursor.BatchMode != 1 || cursor.BatchID != batch.ID) ||
			!enabled && (cursor.BatchMode != 0 || cursor.BatchKey != diagnostics.EventBatchKey(batch.Date, batch.ID)) {
			t.Fatalf("unexpected cursor with compaction enabled=%t: %+v", enabled, cursor)
		}
	}
}

func TestEventArchivePaginationSupportsNewAndLegacyCursors(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	now := time.Now().UTC()
	date := now.Truncate(24 * time.Hour).Add(-24 * time.Hour)
	events := []diagnostics.Event{
		{ID: "archive-page-1", OccurredAt: date.Add(10 * time.Hour), Component: "test"},
		{ID: "archive-page-2", OccurredAt: date.Add(11 * time.Hour), Component: "test"},
		{ID: "archive-page-3", OccurredAt: date.Add(12 * time.Hour), Component: "test"},
	}
	batch := putAppEventBatch(t, ctx, f.service.store, events)
	archiveAt := now.Add(48 * time.Hour)
	if count, err := diagnostics.CompactEventBatches(ctx, f.service.store, batch.Date, diagnostics.EventArchiveDefaultMaxBytes,
		f.service.diagnosticsConfig().EventRetention, archiveAt); err != nil || count != 1 {
		t.Fatalf("compact count=%d error=%v", count, err)
	}
	legacyKey := diagnostics.EventBatchKey(batch.Date, batch.ID)
	cursor := diagnosticCursor{Phase: 1, BatchMode: 1}
	for index, event := range events {
		page := eventPage{diagnosticPage: diagnosticPage[diagnostics.Event]{Items: []diagnostics.Event{}, Scanned: 0}, HistoryBefore: now.Add(-f.service.diagnosticsConfig().EventRetention)}
		if err := f.service.appendArchivedDiagnosticBatchPage(ctx, &page, url.Values{}, time.Time{}, time.Time{}, &cursor, 1); err != nil {
			t.Fatalf("archived page %d: %v", index, err)
		}
		if len(page.Items) != 1 || page.Items[0].ID != event.ID {
			t.Fatalf("archived page %d items=%+v cursor=%+v", index, page.Items, cursor)
		}
	}
	if cursor.Phase != 2 {
		t.Fatalf("new cursor did not finish: %+v", cursor)
	}
	legacy := diagnosticCursor{Phase: 1, BatchKey: legacyKey}
	page := eventPage{diagnosticPage: diagnosticPage[diagnostics.Event]{Items: []diagnostics.Event{}}, HistoryBefore: now.Add(-f.service.diagnosticsConfig().EventRetention)}
	if err := f.service.appendLegacyDiagnosticBatchPage(ctx, &page, url.Values{}, time.Time{}, time.Time{}, &legacy, 1); err != nil {
		t.Fatalf("legacy physical cursor: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != events[0].ID {
		t.Fatalf("legacy cursor items=%+v", page.Items)
	}
	if _, err := f.service.store.Head(ctx, legacyKey); err != nil {
		t.Fatalf("legacy source disappeared during grace period: %v", err)
	}
}

func TestHistoryCleanupRangeRemovesSelectedArchivedBatchAndPreservesLegacySourceGrace(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	now := time.Now().UTC()
	retention := 8*24*time.Hour + now.Sub(now.Truncate(24*time.Hour)) - 12*time.Hour
	f.service.cfg.Diagnostics.EventRetention = retention
	cutoff := now.Add(-retention)
	events := []diagnostics.Event{
		{ID: "archive-clean-1", OccurredAt: cutoff.Add(-time.Minute), Component: "test"},
		{ID: "archive-clean-2", OccurredAt: cutoff.Add(-30 * time.Second), Component: "test"},
	}
	batch := putAppEventBatch(t, ctx, f.service.store, events)
	crossBatch := putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{
		{ID: "archive-cross-before", OccurredAt: cutoff.Add(-3 * time.Minute), Component: "test"},
		{ID: "archive-cross-inside", OccurredAt: cutoff.Add(-time.Minute), Component: "test"},
	})
	archiveAt := now.Add(2 * time.Hour)
	if count, err := diagnostics.CompactEventBatches(ctx, f.service.store, batch.Date, diagnostics.EventArchiveDefaultMaxBytes, retention, archiveAt); err != nil || count != 2 {
		t.Fatalf("compact count=%d error=%v", count, err)
	}
	manifestKey := diagnostics.EventArchiveManifestKey(batch.Date)
	manifestEntry, err := f.service.store.Head(ctx, manifestKey)
	if err != nil {
		t.Fatal(err)
	}
	from := cutoff.Add(-2 * time.Minute)
	preview := completeHistoryRangePreview(t, f.service, historyCleanupRangeRequest{Category: "diagnostic_events", From: from, To: cutoff})
	if preview.Status != "completed" || preview.SegmentItems != 1 || preview.Counts.Eligible != 1 || preview.Counts.Protected != 1 ||
		preview.Counts.SkipReasons["cross_range_batch"] != 1 {
		t.Fatalf("archive cleanup preview=%+v", preview)
	}
	task, status, err := f.service.submitHistoryCleanup(ctx, "operator", "archive-range-cleanup", historyCleanupExecutionRequest{PreviewID: preview.ID, SegmentID: preview.SegmentID})
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("submit cleanup status=%d error=%v", status, err)
	}
	job, err := f.service.backgroundQueue().Read(ctx, historyCleanupWorkKind, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for range 16 {
		_, done, err := f.service.historyCleanupStep(ctx, &job)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
	}
	operation, _, err := inventory.Read[historyCleanupOperation](ctx, f.service.store, historyCleanupOperationKey(task.ID))
	if err != nil || operation.Status != "completed" || operation.Counts["diagnostic_events"].Deleted != 1 {
		t.Fatalf("cleanup operation=%+v error=%v", operation, err)
	}
	if _, found, err := diagnostics.ReadArchivedEventBatch(ctx, f.service.store, batch.Date, batch.ID); !found || !errors.Is(err, diagnostics.ErrBatchHistoryExpired) {
		t.Fatalf("removed batch found=%t error=%v", found, err)
	}
	if retained, found, err := diagnostics.ReadArchivedEventBatch(ctx, f.service.store, crossBatch.Date, crossBatch.ID); err != nil || !found || retained.ContentSHA256 != crossBatch.ContentSHA256 {
		t.Fatalf("cross-range batch found=%t batch=%+v error=%v", found, retained, err)
	}
	if _, err := f.service.store.Head(ctx, diagnostics.EventBatchKey(batch.Date, batch.ID)); err != nil {
		t.Fatalf("legacy batch source removed before cursor grace expired: %v", err)
	}
	if current, err := f.service.store.Head(ctx, manifestKey); err != nil || current.Version == manifestEntry.Version {
		t.Fatalf("archive manifest was not conditionally rewritten: before=%s after=%+v error=%v", manifestEntry.Version, current, err)
	}
}

func putAppEventBatch(t *testing.T, ctx context.Context, store storage.Store, events []diagnostics.Event) diagnostics.EventBatch {
	t.Helper()
	batch, err := diagnostics.PrepareEventBatch(events, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := putHistoryCleanupJSON(ctx, store, diagnostics.EventBatchKey(batch.Date, batch.ID), batch, storage.PutOptions{IfAbsent: true}); err != nil {
		t.Fatal(err)
	}
	return batch
}
