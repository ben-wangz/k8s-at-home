package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"registry-hub/internal/diagnostics"
	"registry-hub/internal/storage"
)

func TestEventArchiveRangeCleanupResumesAcrossRequestBudgets(t *testing.T) {
	ctx := context.Background()
	f := newStagedAcceptanceFixture(t, 1<<20)
	now := time.Now().UTC()
	cutoff := now.Truncate(24 * time.Hour).Add(-8*24*time.Hour + 12*time.Hour)
	f.service.cfg.Diagnostics.EventRetention = now.Sub(cutoff)
	date := cutoff.Format("20060102")
	const count = 96
	for group := range count / diagnostics.EventArchiveBatchesPerCommit {
		var entries []storage.Entry
		for index := range diagnostics.EventArchiveBatchesPerCommit {
			batch := putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{
				ID: fmt.Sprintf("%d-%d", group, index), OccurredAt: cutoff.Add(-time.Minute),
			}})
			entry, err := f.service.store.Head(ctx, diagnostics.EventBatchKey(date, batch.ID))
			if err != nil {
				t.Fatal(err)
			}
			entries = append(entries, entry)
		}
		archiveAt := now.Add(2 * time.Hour)
		if size, err := diagnostics.CompactEventBatchPage(ctx, ctx, f.service.store, date, entries,
			diagnostics.EventArchiveDefaultMaxBytes, now.Sub(cutoff), archiveAt); err != nil || size != len(entries) {
			t.Fatalf("compaction group %d = %d, %v", group, size, err)
		}
		for _, entry := range entries {
			if _, deleted, err := diagnostics.ReclaimArchivedEventBatchEntry(ctx, f.service.store, date, entry, archiveAt.Add(time.Hour)); err != nil || !deleted {
				t.Fatalf("reclaim %s = %t, %v", entry.Key, deleted, err)
			}
		}
	}
	preview := completeHistoryRangePreview(t, f.service, historyCleanupRangeRequest{
		Category: "diagnostic_events", From: cutoff.Add(-2 * time.Minute), To: cutoff,
	})
	if preview.Counts.Eligible != count || preview.SegmentItems != count/diagnostics.EventArchiveBatchesPerCommit {
		t.Fatalf("range preview = %+v", preview)
	}
	operation, steps := runEventArchiveCleanup(t, f.service, historyCleanupExecutionRequest{PreviewID: preview.ID, SegmentID: preview.SegmentID})
	if steps < 5 || operation.Counts["diagnostic_events"].Deleted != count {
		t.Fatalf("cleanup after %d steps = %+v", steps, operation)
	}
	manifest, _, err := diagnostics.ReadEventArchiveManifest(ctx, f.service.store, date)
	if err != nil || len(manifest.Archives) != 0 || len(manifest.Batches) != count {
		t.Fatalf("tombstone manifest = %+v, %v", manifest, err)
	}
	if err := diagnostics.WithEventDayLease(ctx, f.service.store, date, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("date lease is still held: %v", err)
	}
}

func TestEventArchiveRangeCountsProtectedBatchesAfterGenerationChange(t *testing.T) {
	for _, reclaim := range []bool{false, true} {
		t.Run(fmt.Sprintf("reclaimed=%t", reclaim), func(t *testing.T) {
			ctx := context.Background()
			f := newStagedAcceptanceFixture(t, 1<<20)
			now := time.Now().UTC()
			cutoff := now.Truncate(24 * time.Hour).Add(-8*24*time.Hour + 12*time.Hour)
			retention := now.Sub(cutoff)
			f.service.cfg.Diagnostics.EventRetention = retention
			var selected []diagnostics.EventBatch
			var selectedBytes int64
			for _, id := range []string{"selected-one", "selected-two"} {
				batch := putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{ID: id, OccurredAt: cutoff.Add(-time.Minute)}})
				entry, err := f.service.store.Head(ctx, diagnostics.EventBatchKey(batch.Date, batch.ID))
				if err != nil {
					t.Fatal(err)
				}
				selected = append(selected, batch)
				selectedBytes += entry.Size
			}
			other := putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{
				ID: "concurrent-removal", OccurredAt: cutoff.Add(-time.Hour),
			}})
			if count, err := diagnostics.CompactEventBatches(ctx, f.service.store, other.Date,
				diagnostics.EventArchiveDefaultMaxBytes, retention, now.Add(2*time.Hour)); err != nil || count != 3 {
				t.Fatalf("compaction = %d, %v", count, err)
			}
			manifest, _, err := diagnostics.ReadEventArchiveManifest(ctx, f.service.store, other.Date)
			if err != nil || len(manifest.Archives) != 1 {
				t.Fatalf("initial manifest = %+v, %v", manifest, err)
			}
			generation, err := f.service.store.Head(ctx, manifest.Archives[0].Key)
			if err != nil {
				t.Fatal(err)
			}
			preview := completeHistoryRangePreview(t, f.service, historyCleanupRangeRequest{
				Category: "diagnostic_events", From: cutoff.Add(-2 * time.Minute), To: cutoff,
			})
			if preview.Counts.Eligible != 2 || preview.Counts.EligibleBytes != selectedBytes || preview.SegmentItems != 1 {
				t.Fatalf("preview = %+v", preview)
			}
			if result, err := diagnostics.RewriteEventArchiveGeneration(ctx, ctx, f.service.store, generation,
				[]string{other.ID}, diagnostics.EventArchiveDefaultMaxBytes); err != nil || result.Batches != 1 {
				t.Fatalf("concurrent rewrite = %+v, %v", result, err)
			}
			if reclaim {
				manifest, _, err := diagnostics.ReadEventArchiveManifest(ctx, f.service.store, other.Date)
				if err != nil {
					t.Fatal(err)
				}
				if deleted, err := diagnostics.ReclaimOrphanEventArchive(ctx, f.service.store, generation, manifest.UpdatedAt.Add(time.Hour)); err != nil || !deleted {
					t.Fatalf("reclaim previous generation = %t, %v", deleted, err)
				}
			}
			operation, _ := runEventArchiveCleanup(t, f.service, historyCleanupExecutionRequest{PreviewID: preview.ID, SegmentID: preview.SegmentID})
			counts := operation.Counts["diagnostic_events"]
			if counts.Protected != 2 || counts.ProtectedBytes != selectedBytes || counts.Skipped != 2 ||
				counts.SkipReasons["version_changed"] != 2 || counts.Deleted != 0 || counts.Missing != 0 {
				t.Fatalf("expected two protected batches with %d source bytes, counts = %+v", selectedBytes, counts)
			}
			for _, batch := range selected {
				eventBatch, found, err := diagnostics.ReadArchivedEventBatch(ctx, f.service.store, batch.Date, batch.ID)
				if err != nil || !found || eventBatch.ContentSHA256 != batch.ContentSHA256 {
					t.Fatalf("protected batch %s is unreadable: found=%t err=%v", batch.ID, found, err)
				}
			}
		})
	}
}
