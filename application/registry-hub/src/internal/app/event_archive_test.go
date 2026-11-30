package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"testing"
	"time"

	"registry-hub/internal/auth"
	"registry-hub/internal/config"
	"registry-hub/internal/diagnostics"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
)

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
