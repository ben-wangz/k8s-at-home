package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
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

func TestEventArchiveConfirmsUnknownCommitsAndResumesPartialSourceReclamation(t *testing.T) {
	ctx := context.Background()
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour).Add(-24 * time.Hour)
	date := day.Format("20060102")
	first := putTestEventBatch(t, ctx, store, []Event{{ID: "archive-commit-a", OccurredAt: day.Add(12 * time.Hour), Component: "test"}})
	second := putTestEventBatch(t, ctx, store, []Event{{ID: "archive-commit-b", OccurredAt: day.Add(13 * time.Hour), Component: "test"}})
	faults := &eventArchiveFaultStore{
		Store:              store,
		unknownPutPrefixes: []string{EventArchiveObjectPrefix(date)},
		unknownPutKeys:     map[string]bool{EventArchiveManifestKey(date): true},
	}
	archiveAt := now.Add(48 * time.Hour)
	if count, err := CompactEventBatches(ctx, faults, date, EventArchiveDefaultMaxBytes, 7*24*time.Hour, archiveAt); err != nil || count != 2 {
		t.Fatalf("compaction did not confirm committed unknown writes: count=%d error=%v", count, err)
	}

	ids := []string{first.ID, second.ID}
	sort.Strings(ids)
	faults.unknownDeleteKey = EventBatchKey(date, ids[0])
	faults.failedDeleteKey = EventBatchKey(date, ids[1])
	if count, err := reclaimTestArchivedSources(ctx, faults, date, archiveAt.Add(EventArchiveBatchGrace+time.Minute)); !errors.Is(err, storage.ErrUnavailable) || count != 1 {
		t.Fatalf("interrupted reclamation count=%d error=%v, want one confirmed delete and one interrupted delete", count, err)
	}
	faults.failedDeleteKey = ""
	if count, err := reclaimTestArchivedSources(ctx, faults, date, archiveAt.Add(EventArchiveBatchGrace+time.Minute)); err != nil || count != 1 {
		t.Fatalf("resumed reclamation count=%d error=%v", count, err)
	}
	for _, batch := range []EventBatch{first, second} {
		if _, err := store.Head(ctx, EventBatchKey(date, batch.ID)); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("source %s remains after resumed reclamation: %v", batch.ID, err)
		}
		if archived, found, err := ReadArchivedEventBatch(ctx, store, date, batch.ID); err != nil || !found || archived.ID != batch.ID {
			t.Fatalf("archive %s unavailable after source removal: found=%t error=%v", batch.ID, found, err)
		}
	}
}

func TestEventArchiveOrphanAfterUnconfirmedPublishIsReclaimedAfterRetry(t *testing.T) {
	ctx := context.Background()
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour).Add(-24 * time.Hour)
	date := day.Format("20060102")
	batch := putTestEventBatch(t, ctx, store, []Event{{ID: "archive-orphan", OccurredAt: day.Add(12 * time.Hour), Component: "test"}})
	faults := &eventArchiveFaultStore{
		Store:               store,
		unknownPutPrefixes:  []string{EventArchiveObjectPrefix(date)},
		getFailureKeyPrefix: EventArchiveObjectPrefix(date),
		getFailures:         1,
	}
	archiveAt := now.Add(48 * time.Hour)
	if _, err := CompactEventBatches(ctx, faults, date, EventArchiveDefaultMaxBytes, 7*24*time.Hour, archiveAt); !errors.Is(err, storage.ErrUnavailable) {
		t.Fatalf("compaction error=%v, want failed confirmation read", err)
	}
	if _, _, err := ReadEventArchiveManifest(ctx, store, date); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("manifest was published without verifying archive contents: %v", err)
	}
	orphans, err := listEventBatchEntries(ctx, store, EventArchiveObjectPrefix(date))
	if err != nil || len(orphans) != 1 {
		t.Fatalf("orphan archives=%+v error=%v", orphans, err)
	}
	if count, err := CompactEventBatches(ctx, store, date, EventArchiveDefaultMaxBytes, 7*24*time.Hour, archiveAt); err != nil || count != 1 {
		t.Fatalf("retry compaction count=%d error=%v", count, err)
	}
	if deleted, err := ReclaimOrphanEventArchive(ctx, store, orphans[0], archiveAt.Add(EventArchiveBatchGrace+time.Minute)); err != nil || !deleted {
		t.Fatalf("orphan archive reclaim deleted=%t error=%v", deleted, err)
	}
	if _, found, err := ReadArchivedEventBatch(ctx, store, date, batch.ID); err != nil || !found {
		t.Fatalf("published retry is unreadable: found=%t error=%v", found, err)
	}
}

func TestEventArchiveCustomLimitSplitsEveryArchiveBelowLimit(t *testing.T) {
	ctx := context.Background()
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour).Add(-24 * time.Hour)
	date := day.Format("20060102")
	for index, id := range []string{"archive-limit-a", "archive-limit-b"} {
		batch := putTestEventBatch(t, ctx, store, []Event{{
			ID: id, OccurredAt: day.Add(time.Duration(12+index) * time.Hour), Component: "test", ErrorSummary: strings.Repeat("x", 36<<10),
		}})
		if batch.Date != date {
			t.Fatalf("batch date=%s, want %s", batch.Date, date)
		}
	}
	limit := 64<<10 + 1024
	archiveAt := now.Add(48 * time.Hour)
	if count, err := CompactEventBatches(ctx, store, date, limit, 7*24*time.Hour, archiveAt); err != nil || count != 2 {
		t.Fatalf("custom-limit compaction count=%d error=%v", count, err)
	}
	manifest, _, err := ReadEventArchiveManifest(ctx, store, date)
	if err != nil || len(manifest.Archives) != 2 {
		t.Fatalf("custom limit did not split archives: archives=%d error=%v", len(manifest.Archives), err)
	}
	for _, archive := range manifest.Archives {
		if archive.Size >= int64(limit) || archive.Size >= EventArchiveMaxBytes {
			t.Fatalf("archive %s size=%d violates limit %d", archive.Key, archive.Size, limit)
		}
	}
}

func TestEventArchiveManifestByteCapacityKeepsOverflowPhysical(t *testing.T) {
	for _, tc := range []struct {
		room int
		want int
	}{{128, 0}, {1000, 1}} {
		t.Run(fmt.Sprint(tc.room), func(t *testing.T) {
			ctx := context.Background()
			store, err := filesystem.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			now := time.Now().UTC()
			day := now.Truncate(24 * time.Hour).Add(-24 * time.Hour)
			var batches []EventBatch
			for _, id := range []string{"byte-limit-a", "byte-limit-b"} {
				batches = append(batches, putTestEventBatch(t, ctx, store, []Event{{ID: id, OccurredAt: day.Add(time.Hour)}}))
			}
			date := batches[0].Date
			putNearlyFullArchiveManifest(t, ctx, store, EventArchiveManifest{
				SchemaVersion: 1, Date: date, Revision: 1, UpdatedAt: now,
				Archives: []EventArchiveObject{}, Batches: map[string]EventArchiveLocation{},
			}, "", tc.room)
			for _, want := range []int{tc.want, 0} {
				count, err := CompactEventBatches(ctx, store, date, EventArchiveDefaultMaxBytes, 7*24*time.Hour, now.Add(2*time.Hour))
				if err != nil || count != want {
					t.Fatalf("compact count=%d, want %d, error=%v", count, want, err)
				}
			}
			archives, _, err := storage.Scan(ctx, store, EventArchiveObjectPrefix(date), "", 8)
			if err != nil || len(archives) != tc.want {
				t.Fatalf("archive objects=%v, want %d, error=%v", archives, tc.want, err)
			}
			for _, batch := range batches {
				if _, err := store.Head(ctx, EventBatchKey(date, batch.ID)); err != nil {
					t.Fatalf("physical batch lost: %v", err)
				}
			}
		})
	}
}

func TestEventArchiveRewriteChecksManifestCapacityBeforeSplitting(t *testing.T) {
	ctx := context.Background()
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour).Add(-24 * time.Hour)
	date := day.Format("20060102")
	var ids []string
	for i := range 4 {
		batch := putTestEventBatch(t, ctx, store, []Event{{
			ID: fmt.Sprint(i), OccurredAt: day.Add(time.Hour), ErrorSummary: strings.Repeat("x", 40<<10),
		}})
		ids = append(ids, batch.ID)
	}
	if count, err := CompactEventBatches(ctx, store, date, EventArchiveDefaultMaxBytes, 7*24*time.Hour, now.Add(2*time.Hour)); count != 4 || err != nil {
		t.Fatalf("initial compaction count=%d, error=%v", count, err)
	}
	manifest, version, err := ReadEventArchiveManifest(ctx, store, date)
	if err != nil || len(manifest.Archives) != 1 {
		t.Fatalf("initial manifest has %d archives, error=%v", len(manifest.Archives), err)
	}
	version = putNearlyFullArchiveManifest(t, ctx, store, manifest, version, 128)
	source, err := store.Head(ctx, manifest.Archives[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	_, err = RewriteEventArchiveGeneration(ctx, ctx, store, source, ids[:1], BatchMaxBytes+1024)
	if !errors.Is(err, storage.ErrUnavailable) {
		t.Fatalf("rewrite over capacity returned %v", err)
	}
	archives, _, err := storage.Scan(ctx, store, EventArchiveObjectPrefix(date), "", 8)
	if err != nil || len(archives) != 1 || archives[0].Key != source.Key {
		t.Fatalf("archive objects after rejected rewrite=%v, error=%v", archives, err)
	}
	if entry, err := store.Head(ctx, EventArchiveManifestKey(date)); err != nil || entry.Version != version {
		t.Fatalf("rejected rewrite changed manifest: %v", err)
	}
}

func putNearlyFullArchiveManifest(t *testing.T, ctx context.Context, store storage.Store, manifest EventArchiveManifest, version string, room int) string {
	t.Helper()
	for i := range 4000 {
		manifest.Batches[fmt.Sprintf("%064x", i)] = EventArchiveLocation{
			Deleted: true, SourceVersion: strings.Repeat("x", 840),
			SourceModTime: manifest.UpdatedAt.UnixNano(), SourceSize: 1, ArchivedAt: manifest.UpdatedAt,
		}
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("%064x", 0)
	location := manifest.Batches[id]
	location.SourceVersion += strings.Repeat("x", EventArchiveManifestMaxBytes-room-len(data))
	manifest.Batches[id] = location
	version, err = PutEventArchiveManifest(ctx, store, manifest, version)
	if err != nil {
		t.Fatal(err)
	}
	return version
}

func TestEventArchiveSourceReclamationRejectsReplacedSourceVersion(t *testing.T) {
	ctx := context.Background()
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour).Add(-24 * time.Hour)
	date := day.Format("20060102")
	batch := putTestEventBatch(t, ctx, store, []Event{{ID: "archive-source-replaced", OccurredAt: day.Add(12 * time.Hour), Component: "test"}})
	archiveAt := now.Add(48 * time.Hour)
	if count, err := CompactEventBatches(ctx, store, date, EventArchiveDefaultMaxBytes, 7*24*time.Hour, archiveAt); err != nil || count != 1 {
		t.Fatalf("compaction count=%d error=%v", count, err)
	}
	key := EventBatchKey(date, batch.ID)
	previous, err := store.Head(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	replacement, err := store.Put(ctx, key, bytes.NewReader(data), int64(len(data)), storage.PutOptions{IfMatch: previous.Version})
	if err != nil || replacement.Version == previous.Version {
		t.Fatalf("replace source version=%s previous=%s error=%v", replacement.Version, previous.Version, err)
	}
	if handled, deleted, err := ReclaimArchivedEventBatchEntry(ctx, store, date, replacement, archiveAt.Add(EventArchiveBatchGrace+time.Minute)); err != nil || handled || deleted {
		t.Fatalf("archive sweep claimed a replacement: handled=%t deleted=%t error=%v", handled, deleted, err)
	}
	if current, err := store.Head(ctx, key); err != nil || current.Version != replacement.Version {
		t.Fatalf("replacement source was removed or changed: entry=%+v error=%v", current, err)
	}
	if archived, found, err := ReadArchivedEventBatch(ctx, store, date, batch.ID); err != nil || !found || archived.ContentSHA256 != batch.ContentSHA256 {
		t.Fatalf("archive became unreadable after source conflict: found=%t error=%v", found, err)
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

type eventArchiveFaultStore struct {
	storage.Store
	unknownPutPrefixes  []string
	unknownPutKeys      map[string]bool
	getFailureKeyPrefix string
	getFailures         int
	unknownDeleteKey    string
	failedDeleteKey     string
}

func (s *eventArchiveFaultStore) Get(ctx context.Context, key string) (storage.Object, error) {
	if s.getFailures > 0 && strings.HasPrefix(key, s.getFailureKeyPrefix) {
		s.getFailures--
		return storage.Object{}, storage.ErrUnavailable
	}
	return s.Store.Get(ctx, key)
}

func (s *eventArchiveFaultStore) Put(ctx context.Context, key string, body io.Reader, size int64, options storage.PutOptions) (storage.Entry, error) {
	entry, err := s.Store.Put(ctx, key, body, size, options)
	if err != nil {
		return entry, err
	}
	unknown := s.unknownPutKeys[key]
	for _, prefix := range s.unknownPutPrefixes {
		unknown = unknown || strings.HasPrefix(key, prefix)
	}
	if unknown {
		delete(s.unknownPutKeys, key)
		return entry, storage.ErrUnknownCommit
	}
	return entry, nil
}

func (s *eventArchiveFaultStore) DeleteIfMatch(ctx context.Context, key, version string) error {
	if key == s.failedDeleteKey {
		return storage.ErrUnavailable
	}
	err := s.Store.DeleteIfMatch(ctx, key, version)
	if err == nil && key == s.unknownDeleteKey {
		s.unknownDeleteKey = ""
		return storage.ErrUnknownCommit
	}
	return err
}
