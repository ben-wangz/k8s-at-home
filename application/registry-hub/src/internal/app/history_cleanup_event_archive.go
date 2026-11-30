package app

import (
	"context"
	"errors"
	"registry-hub/internal/diagnostics"
	"registry-hub/internal/storage"
	"strings"
	"time"
)

func historyCleanupBatchIdentity(key string) (string, string, bool) {
	relative := strings.TrimPrefix(key, diagnostics.BatchPrefix)
	if relative == key {
		return "", "", false
	}
	date, name, ok := strings.Cut(relative, "/")
	id, suffix := strings.CutSuffix(name, ".json")
	if !ok || !validHistoryEventDate(date) || !suffix || strings.Contains(id, "/") || len(id) != 64 {
		return "", "", false
	}
	return date, id, true
}

func validHistoryEventDate(value string) bool {
	parsed, err := time.Parse("20060102", value)
	return err == nil && parsed.UTC().Format("20060102") == value
}

func (c historyCleanupCandidate) cleanupSize(size int64) (int64, int64) {
	if c.Archive != nil {
		return c.Archive.LogicalCount, c.Archive.LogicalBytes
	}
	return 1, size
}

func classifyCutoffEventArchive(ctx context.Context, store storage.Store, entry storage.Entry, date string) (historyCleanupCandidate, error) {
	day, _ := time.Parse("20060102", date)
	candidate, inRange, err := classifyHistoryCleanupEventArchive(ctx, store, entry, date,
		historyCleanupRange{From: day, To: day.Add(24 * time.Hour)}, nil)
	if err != nil {
		return historyCleanupCandidate{}, err
	}
	if !inRange {
		return historyCleanupCandidate{Ignore: true}, nil
	}
	if !candidate.Eligible {
		return historyCleanupCandidate{Reason: candidate.Reason}, nil
	}
	return historyCleanupCandidate{Eligible: true, Archive: &candidate.Reference}, nil
}

func classifyHistoryCleanupEventArchive(ctx context.Context, store storage.Store, entry storage.Entry, date string, scope historyCleanupRange, requestedIDs []string) (historyCleanupRangeCandidate, bool, error) {
	manifest, _, err := diagnostics.ReadEventArchiveManifest(ctx, store, date)
	if errors.Is(err, storage.ErrNotFound) {
		return historyCleanupRangeCandidate{}, false, nil
	}
	if err != nil {
		return historyCleanupRangeCandidate{}, false, err
	}
	ref := historyCleanupRef(entry)
	requested := make(map[string]bool, len(requestedIDs))
	for _, id := range requestedIDs {
		location, ok := manifest.Batches[id]
		if !ok || !location.Deleted && location.ArchiveKey != entry.Key {
			return historyCleanupRangeCandidate{Reason: "version_changed"}, true, nil
		}
		if location.Deleted {
			addHistoryCleanupArchiveBatch(&ref, id, location.SourceSize, time.Time{})
		}
		requested[id] = true
	}
	if len(requestedIDs) > 0 && len(ref.ArchiveBatchIDs) == len(requestedIDs) {
		return historyCleanupRangeCandidate{Eligible: true, Reference: ref}, true, nil
	}
	archive, batches, err := diagnostics.ReadEventArchiveGeneration(ctx, store, manifest, entry.Key)
	if errors.Is(err, storage.ErrNotFound) && archive.Key == "" {
		return historyCleanupRangeCandidate{}, false, nil
	}
	if err != nil {
		return historyCleanupRangeCandidate{}, false, err
	}
	current, err := store.Head(ctx, entry.Key)
	if err != nil {
		return historyCleanupRangeCandidate{}, false, err
	}
	if archive.Version != current.Version || historyCleanupReferenceChanged(ref, current) {
		return historyCleanupRangeCandidate{Reason: "version_changed"}, true, nil
	}
	ref.Key, ref.Version, ref.Fingerprint, ref.Size, ref.ModTime = current.Key, current.Version, current.MetadataFingerprint, current.Size, current.ModTime
	var protectedCount, protectedBytes int64
	for _, item := range batches {
		batch := item.Batch
		if len(requested) > 0 && !requested[batch.ID] {
			continue
		}
		inRange, allInRange, oldest := historyCleanupArchiveBatchScope(batch, scope)
		if allInRange {
			addHistoryCleanupArchiveBatch(&ref, batch.ID, item.SourceSize, oldest)
			continue
		}
		if inRange {
			protectedCount++
			protectedBytes += item.SourceSize
		}
	}
	if len(requestedIDs) > 0 && len(ref.ArchiveBatchIDs) != len(requestedIDs) {
		return historyCleanupRangeCandidate{Reason: "version_changed"}, true, nil
	}
	candidate := historyCleanupRangeCandidate{
		Eligible: ref.LogicalCount > 0, Reference: ref, ProtectedCount: protectedCount, ProtectedBytes: protectedBytes,
	}
	if protectedCount > 0 {
		candidate.Reason = "cross_range_batch"
		candidate.ProtectedReasons = map[string]int64{"cross_range_batch": protectedCount}
	}
	return candidate, candidate.Eligible || protectedCount > 0, nil
}

func historyCleanupArchiveBatchScope(batch diagnostics.EventBatch, scope historyCleanupRange) (inRange, allInRange bool, oldest time.Time) {
	allInRange = true
	for _, event := range batch.Events {
		matched := historyCleanupTimeInRange(event.OccurredAt, scope)
		inRange, allInRange = inRange || matched, allInRange && matched
		if oldest.IsZero() || event.OccurredAt.Before(oldest) {
			oldest = event.OccurredAt
		}
	}
	return inRange, allInRange, oldest
}

func addHistoryCleanupArchiveBatch(ref *historyCleanupCandidateRef, id string, size int64, oldest time.Time) {
	ref.ArchiveBatchIDs = append(ref.ArchiveBatchIDs, id)
	ref.LogicalCount++
	ref.LogicalBytes += size
	if ref.At.IsZero() || !oldest.IsZero() && oldest.Before(ref.At) {
		ref.At = oldest
	}
}

func (s *Service) removeHistoryCleanupArchivedBatches(ctx context.Context, ref historyCleanupCandidateRef) (historyCleanupEntryProgress, error) {
	result, err := diagnostics.RewriteEventArchiveGeneration(ctx, withHistoryCleanupCheckpointBudget(ctx), s.store,
		historyCleanupCandidateEntry(ref), ref.ArchiveBatchIDs, int(s.diagnosticsConfig().EventArchiveMaxBytes))
	if err != nil {
		return historyCleanupEntryProgress{}, err
	}
	return historyCleanupEntryProgress{Deleted: result.Batches, DeletedBytes: result.Bytes}, nil
}

func (s *Service) finishCutoffEventArchive(ctx context.Context, operation historyCleanupOperation, progress historyCleanupProgress, category string) (historyCleanupProgress, bool, error) {
	ref := *progress.CutoffArchive
	cursor := &progress.Cursor
	if category != "diagnostic_events" || cursor.Offset < 0 || cursor.Offset >= len(cursor.Entries) || cursor.Entries[cursor.Offset].Key != ref.Key {
		return progress, false, storage.ErrCorruptObject
	}
	outcome, err := s.removeHistoryCleanupArchivedBatches(ctx, ref)
	counts := progress.Counts[category]
	switch {
	case errors.Is(err, storage.ErrConditionFailed):
		counts.Protected += ref.LogicalCount
		counts.ProtectedBytes += ref.LogicalBytes
		counts.Skipped += ref.LogicalCount
		counts.SkipReasons["version_changed"] += ref.LogicalCount
	case errors.Is(err, storage.ErrNotFound):
		counts.Unconfirmed += ref.LogicalCount
	case err != nil:
		return progress, false, err
	default:
		counts.Deleted += outcome.Deleted
		counts.DeletedBytes += outcome.DeletedBytes
	}
	progress.Counts[category] = counts
	progress.CutoffArchive = nil
	cursor.Advance()
	return progress, false, s.saveHistoryCleanupOperation(ctx, operation, progress, false)
}

func (s *Service) confirmRetiredHistoryCleanupArchive(ctx context.Context, ref historyCleanupCandidateRef) (historyCleanupEntryProgress, error) {
	if len(ref.ArchiveBatchIDs) == 0 {
		return historyCleanupEntryProgress{}, nil
	}
	date, ok := diagnostics.EventArchiveGenerationDate(ref.Key)
	if !ok {
		return historyCleanupEntryProgress{}, storage.ErrCorruptObject
	}
	manifest, _, err := diagnostics.ReadEventArchiveManifest(ctx, s.store, date)
	if errors.Is(err, storage.ErrNotFound) {
		return historyCleanupEntryProgress{}, nil
	}
	if err != nil {
		return historyCleanupEntryProgress{}, err
	}
	var outcome historyCleanupEntryProgress
	for _, id := range ref.ArchiveBatchIDs {
		location := manifest.Batches[id]
		if location.Deleted {
			outcome.Deleted++
			outcome.DeletedBytes += location.SourceSize
		} else if location.ArchiveKey != "" && location.ArchiveKey != ref.Key {
			return historyCleanupEntryProgress{}, storage.ErrConditionFailed
		}
	}
	if outcome.Deleted != int64(len(ref.ArchiveBatchIDs)) {
		return historyCleanupEntryProgress{}, nil
	}
	return outcome, nil
}
