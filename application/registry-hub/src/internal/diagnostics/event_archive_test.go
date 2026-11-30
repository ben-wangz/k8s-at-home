package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
)

func reclaimTestArchivedSources(ctx context.Context, store storage.Store, date string, now time.Time) (int, error) {
	entries, err := listEventBatchEntries(ctx, store, BatchPrefix+date+"/")
	if err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		_, deleted, err := ReclaimArchivedEventBatchEntry(ctx, store, date, entry, now)
		if err != nil {
			return count, err
		}
		if deleted {
			count++
		}
	}
	return count, nil
}

func TestEventBatchCompactionKeepsLegacySourceForGraceAndServesArchivedBatch(t *testing.T) {
	ctx := context.Background()
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	date := now.Truncate(24 * time.Hour).Add(-24 * time.Hour).Format("20060102")
	day := now.Truncate(24 * time.Hour).Add(-24 * time.Hour)
	events := []Event{
		{ID: "archive-one-a", OccurredAt: day.Add(12 * time.Hour), Component: "test"},
		{ID: "archive-one-b", OccurredAt: day.Add(13 * time.Hour), Component: "test"},
	}
	batch := putTestEventBatch(t, ctx, store, events)
	archiveAt := now.Add(48 * time.Hour)
	count, err := CompactEventBatches(ctx, store, date, EventArchiveDefaultMaxBytes, 7*24*time.Hour, archiveAt)
	if err != nil || count != 1 {
		t.Fatalf("compact count=%d error=%v", count, err)
	}
	it := NewEventBatchIterator(store, "", "", false, EventBatchDateRange{})
	ref, err := it.Next(ctx)
	if err != nil || ref.BatchID != batch.ID || ref.ArchiveKey == "" {
		t.Fatalf("reference=%+v error=%v", ref, err)
	}
	if next, err := it.Next(ctx); err != nil || next.BatchID != "" {
		t.Fatalf("unexpected next reference=%+v error=%v", next, err)
	}
	read, err := ReadEventBatchReference(ctx, store, date, ref)
	if err != nil || read.ContentSHA256 != batch.ContentSHA256 || len(read.Events) != len(events) {
		t.Fatalf("archived batch=%+v error=%v", read, err)
	}
	if _, err := store.Head(ctx, EventBatchKey(date, batch.ID)); err != nil {
		t.Fatalf("legacy physical batch was removed before grace: %v", err)
	}
	if count, err := reclaimTestArchivedSources(ctx, store, date, archiveAt.Add(EventArchiveBatchGrace-time.Minute)); err != nil || count != 0 {
		t.Fatalf("early reclaim count=%d error=%v", count, err)
	}
	if count, err := reclaimTestArchivedSources(ctx, store, date, archiveAt.Add(EventArchiveBatchGrace+time.Minute)); err != nil || count != 1 {
		t.Fatalf("grace reclaim count=%d error=%v", count, err)
	}
	if _, err := store.Head(ctx, EventBatchKey(date, batch.ID)); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("source batch remains after grace: %v", err)
	}
	replayed, err := (BatchLog{Store: store, Retention: 7 * 24 * time.Hour}).Append(ctx, events, false)
	if err != nil || replayed.ID != batch.ID {
		t.Fatalf("archived batch replay result=%+v error=%v", replayed, err)
	}
}

func TestEventArchiveRewriteTombstonesSelectedBatchAndRetainsOthers(t *testing.T) {
	ctx := context.Background()
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	date := now.Truncate(24 * time.Hour).Add(-24 * time.Hour).Format("20060102")
	day := now.Truncate(24 * time.Hour).Add(-24 * time.Hour)
	first := putTestEventBatch(t, ctx, store, []Event{{ID: "archive-delete", OccurredAt: day.Add(12 * time.Hour), Component: "test"}})
	second := putTestEventBatch(t, ctx, store, []Event{{ID: "archive-retain", OccurredAt: day.Add(13 * time.Hour), Component: "test"}})
	archiveAt := now.Add(48 * time.Hour)
	if count, err := CompactEventBatches(ctx, store, date, EventArchiveDefaultMaxBytes, 7*24*time.Hour, archiveAt); err != nil || count != 2 {
		t.Fatalf("compact count=%d error=%v", count, err)
	}
	manifest, _, err := ReadEventArchiveManifest(ctx, store, date)
	if err != nil {
		t.Fatal(err)
	}
	retiredEntry, err := store.Head(ctx, manifest.Archives[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	result, err := RewriteEventArchiveGeneration(ctx, ctx, store, retiredEntry, []string{first.ID}, EventArchiveDefaultMaxBytes)
	if err != nil || result.Batches != 1 {
		t.Fatalf("rewrite result=%+v error=%v", result, err)
	}
	it := NewEventBatchIterator(store, date, "", false, EventBatchDateRange{})
	ref, err := it.Next(ctx)
	if err != nil || ref.BatchID != second.ID {
		t.Fatalf("post-rewrite ref=%+v error=%v", ref, err)
	}
	if next, err := it.Next(ctx); err != nil || next.BatchID != "" {
		t.Fatalf("unexpected next reference=%+v error=%v", next, err)
	}
	if _, found, err := ReadArchivedEventBatch(ctx, store, date, first.ID); !found || !errors.Is(err, ErrBatchHistoryExpired) {
		t.Fatalf("tombstoned replay found=%t error=%v", found, err)
	}
	current, _, err := ReadEventArchiveManifest(ctx, store, date)
	if err != nil || current.Revision <= manifest.Revision || !current.Batches[first.ID].Deleted {
		t.Fatalf("rewritten manifest=%+v error=%v", current, err)
	}
	if _, err := ReadEventBatchReference(ctx, store, date, ref); err != nil {
		t.Fatalf("retained batch is unreadable: %v", err)
	}
	if deleted, err := ReclaimOrphanEventArchive(ctx, store, retiredEntry, now.Add(EventArchiveBatchGrace-time.Minute)); err != nil || deleted {
		t.Fatalf("retired archive reclaimed before manifest grace: deleted=%t error=%v", deleted, err)
	}
	if deleted, err := ReclaimOrphanEventArchive(ctx, store, retiredEntry, now.Add(EventArchiveBatchGrace+time.Minute)); err != nil || !deleted {
		t.Fatalf("retired archive after manifest grace: deleted=%t error=%v", deleted, err)
	}
}

func TestExpiredEventArchivePublishesTombstonesBeforeGraceReclamation(t *testing.T) {
	ctx := context.Background()
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour).Add(-24 * time.Hour)
	date := day.Format("20060102")
	events := []Event{{ID: "archive-expiry", OccurredAt: day.Add(12 * time.Hour), Component: "test"}}
	batch := putTestEventBatch(t, ctx, store, events)
	archiveAt := now.Add(48 * time.Hour)
	if count, err := CompactEventBatches(ctx, store, date, EventArchiveDefaultMaxBytes, 7*24*time.Hour, archiveAt); err != nil || count != 1 {
		t.Fatalf("compact count=%d error=%v", count, err)
	}
	manifest, _, err := ReadEventArchiveManifest(ctx, store, date)
	if err != nil || len(manifest.Archives) != 1 {
		t.Fatalf("initial manifest=%+v error=%v", manifest, err)
	}
	archiveEntry, err := store.Head(ctx, manifest.Archives[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	expiresAt := now.Add(7*24*time.Hour + time.Hour)
	if count, err := reclaimTestArchivedSources(ctx, store, date, expiresAt); err != nil || count != 1 {
		t.Fatalf("reclaim before expiry count=%d error=%v", count, err)
	}
	if expired, err := ExpireEventArchiveDate(ctx, store, date, 7*24*time.Hour, expiresAt); err != nil || expired {
		t.Fatalf("first expiry pass expired=%t error=%v; want tombstone publication only", expired, err)
	}
	if sealed, err := EventTimeSealed(ctx, store, events[0].OccurredAt); err != nil || !sealed {
		t.Fatalf("archive-only date was not sealed: sealed=%t error=%v", sealed, err)
	}
	current, _, err := ReadEventArchiveManifest(ctx, store, date)
	if err != nil || len(current.Archives) != 0 || !current.Batches[batch.ID].Deleted {
		t.Fatalf("tombstone manifest=%+v error=%v", current, err)
	}
	if _, err := store.Head(ctx, archiveEntry.Key); err != nil {
		t.Fatalf("archive removed before grace period: %v", err)
	}
	if deleted, err := ReclaimOrphanEventArchive(ctx, store, archiveEntry, expiresAt.Add(EventArchiveBatchGrace-time.Minute)); err != nil || deleted {
		t.Fatalf("archive reclaimed before tombstone grace: deleted=%t error=%v", deleted, err)
	}
	if deleted, err := ReclaimOrphanEventArchive(ctx, store, archiveEntry, expiresAt.Add(EventArchiveBatchGrace+time.Minute)); err != nil || !deleted {
		t.Fatalf("archive reclaim after tombstone grace: deleted=%t error=%v", deleted, err)
	}
	if expired, err := ExpireEventArchiveDate(ctx, store, date, 7*24*time.Hour, expiresAt.Add(EventArchiveBatchGrace+time.Minute)); err != nil || !expired {
		t.Fatalf("final expiry pass expired=%t error=%v", expired, err)
	}
	if _, _, err := ReadEventArchiveManifest(ctx, store, date); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expired manifest remains: %v", err)
	}
}

func putTestEventBatch(t *testing.T, ctx context.Context, store storage.Store, events []Event) EventBatch {
	t.Helper()
	batch, err := PrepareEventBatch(events, false)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, EventBatchKey(batch.Date, batch.ID), bytes.NewReader(data), int64(len(data)), storage.PutOptions{IfAbsent: true}); err != nil {
		t.Fatal(err)
	}
	return batch
}
