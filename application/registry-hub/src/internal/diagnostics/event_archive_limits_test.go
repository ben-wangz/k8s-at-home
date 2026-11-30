package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
)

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
