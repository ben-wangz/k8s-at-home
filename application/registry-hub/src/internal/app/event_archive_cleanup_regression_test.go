package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"registry-hub/internal/diagnostics"
	"registry-hub/internal/inventory"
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

func TestEventArchiveCutoffCleanupWithAndWithoutPhysicalSource(t *testing.T) {
	for _, reclaim := range []bool{false, true} {
		t.Run(fmt.Sprintf("reclaimed=%t", reclaim), func(t *testing.T) {
			ctx := context.Background()
			f := newStagedAcceptanceFixture(t, 1<<20)
			now := time.Now().UTC()
			day := now.Truncate(24 * time.Hour).Add(-72 * time.Hour)
			batch := putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{ID: "cutoff", OccurredAt: day.Add(time.Hour)}})
			key := diagnostics.EventBatchKey(batch.Date, batch.ID)
			archiveAt := now.Add(2 * time.Hour)
			if count, err := diagnostics.CompactEventBatches(ctx, f.service.store, batch.Date,
				diagnostics.EventArchiveDefaultMaxBytes, 7*24*time.Hour, archiveAt); err != nil || count != 1 {
				t.Fatalf("compaction = %d, %v", count, err)
			}
			if reclaim {
				entry, err := f.service.store.Head(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				if _, deleted, err := diagnostics.ReclaimArchivedEventBatchEntry(ctx, f.service.store, batch.Date, entry, archiveAt.Add(time.Hour)); err != nil || !deleted {
					t.Fatalf("reclaim = %t, %v", deleted, err)
				}
			}
			preview, err := f.service.createHistoryCleanupPreview(ctx, "operator", historyCleanupPreviewRequest{
				Categories: []string{"diagnostic_events"}, Cutoff: day.Add(25 * time.Hour),
			})
			if err != nil || !preview.Complete || preview.Counts["diagnostic_events"].Eligible != 1 {
				t.Fatalf("cutoff preview = %+v, %v", preview, err)
			}
			operation, _ := runEventArchiveCleanup(t, f.service, historyCleanupExecutionRequest{PreviewID: preview.ID})
			if operation.Counts["diagnostic_events"].Deleted != 1 {
				t.Fatalf("cutoff operation = %+v", operation)
			}
			if _, found, err := diagnostics.ReadArchivedEventBatch(ctx, f.service.store, batch.Date, batch.ID); !found || !errors.Is(err, diagnostics.ErrBatchHistoryExpired) {
				t.Fatalf("archive replay = %t, %v", found, err)
			}
			if !reclaim {
				if _, err := f.service.store.Head(ctx, key); err != nil {
					t.Fatalf("legacy source disappeared before cursor grace: %v", err)
				}
			}
			var page eventPage
			cursor := diagnosticCursor{Phase: 1, BatchMode: 1}
			if err := f.service.appendArchivedDiagnosticBatchPage(ctx, &page, nil, time.Time{}, time.Time{}, &cursor, 1); err != nil || len(page.Items) != 0 || cursor.Phase != 2 {
				t.Fatalf("cutoff batch is still visible: %+v, %v", page.Items, err)
			}
		})
	}
}

func TestEventArchiveCutoffRecoversDeletionAfterCheckpointFailure(t *testing.T) {
	ctx := context.Background()
	f := newStagedAcceptanceFixture(t, 1<<20)
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour).Add(-72 * time.Hour)
	batch := putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{ID: "cutoff-recovery", OccurredAt: day.Add(time.Hour)}})
	source, err := f.service.store.Head(ctx, diagnostics.EventBatchKey(batch.Date, batch.ID))
	if err != nil {
		t.Fatal(err)
	}
	if count, err := diagnostics.CompactEventBatches(ctx, f.service.store, batch.Date,
		diagnostics.EventArchiveDefaultMaxBytes, 7*24*time.Hour, now.Add(2*time.Hour)); err != nil || count != 1 {
		t.Fatalf("compaction = %d, %v", count, err)
	}
	manifest, _, err := diagnostics.ReadEventArchiveManifest(ctx, f.service.store, batch.Date)
	if err != nil || len(manifest.Archives) != 1 {
		t.Fatalf("manifest = %+v, %v", manifest, err)
	}
	generation, err := f.service.store.Head(ctx, manifest.Archives[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := f.service.createHistoryCleanupPreview(ctx, "operator", historyCleanupPreviewRequest{
		Categories: []string{"diagnostic_events"}, Cutoff: day.Add(25 * time.Hour),
	})
	if err != nil || preview.Counts["diagnostic_events"].Eligible != 1 {
		t.Fatalf("cutoff preview = %+v, %v", preview, err)
	}
	task, status, err := f.service.submitHistoryCleanup(ctx, "operator", "cutoff-checkpoint-regression", historyCleanupExecutionRequest{PreviewID: preview.ID})
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("submit cutoff = %d, %v", status, err)
	}
	job, err := f.service.backgroundQueue().Read(ctx, historyCleanupWorkKind, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	fault := &cutoffArchiveCheckpointFault{
		Store: f.service.store, manifestKey: diagnostics.EventArchiveManifestKey(batch.Date), checkpointKey: historyCleanupOperationKey(task.ID),
	}
	f.service.store = fault
	for range 30 {
		progress, done, err := f.service.historyCleanupStep(ctx, &job)
		if errors.Is(err, storage.ErrUnavailable) && fault.failed {
			manifest, _, readErr := diagnostics.ReadEventArchiveManifest(ctx, f.service.store, batch.Date)
			if readErr != nil || !manifest.Batches[batch.ID].Deleted {
				t.Fatalf("checkpoint failed before tombstone committed: %+v, %v", manifest, readErr)
			}
			deleted, err := diagnostics.ReclaimOrphanEventArchive(ctx, f.service.store, generation, manifest.UpdatedAt.Add(time.Hour))
			if err != nil || !deleted {
				t.Fatalf("reclaim retired generation = %t, %v", deleted, err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		if done {
			operation, _, err := inventory.Read[historyCleanupOperation](ctx, f.service.store, fault.checkpointKey)
			counts := operation.Counts["diagnostic_events"]
			if err != nil || !fault.failed || operation.Status != "completed" || counts.Eligible != 1 ||
				counts.Deleted != 1 || counts.DeletedBytes != source.Size || counts.Unconfirmed != 0 {
				t.Fatalf("recovered operation = %+v, checkpoint failed=%t, %v", operation, fault.failed, err)
			}
			return
		}
		job.Progress, err = json.Marshal(progress)
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("cutoff cleanup did not finish after checkpoint failure")
}

type cutoffArchiveCheckpointFault struct {
	storage.Store
	manifestKey   string
	checkpointKey string
	rewritten     bool
	failed        bool
}

func (s *cutoffArchiveCheckpointFault) Put(ctx context.Context, key string, reader io.Reader, size int64, options storage.PutOptions) (storage.Entry, error) {
	if key == s.checkpointKey && s.rewritten && !s.failed {
		s.failed = true
		return storage.Entry{}, storage.ErrUnavailable
	}
	entry, err := s.Store.Put(ctx, key, reader, size, options)
	if key == s.manifestKey && err == nil {
		s.rewritten = true
	}
	return entry, err
}

func runEventArchiveCleanup(t *testing.T, service *Service, request historyCleanupExecutionRequest) (historyCleanupOperation, int) {
	t.Helper()
	ctx := context.Background()
	task, status, err := service.submitHistoryCleanup(ctx, "operator", "archive-cleanup-regression", request)
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("submit cleanup = %d, %v", status, err)
	}
	job, err := service.backgroundQueue().Read(ctx, historyCleanupWorkKind, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for step := range 40 {
		progress, done, err := service.historyCleanupStep(ctx, &job)
		if err != nil {
			t.Fatalf("cleanup step %d: %v", step, err)
		}
		if done {
			operation, _, err := inventory.Read[historyCleanupOperation](ctx, service.store, historyCleanupOperationKey(task.ID))
			if err != nil || operation.Status != "completed" {
				t.Fatalf("cleanup result = %+v, %v", operation, err)
			}
			return operation, step + 1
		}
		job.Progress, err = json.Marshal(progress)
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("cleanup did not finish across worker steps")
	return historyCleanupOperation{}, 0
}
