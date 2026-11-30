package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
)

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
