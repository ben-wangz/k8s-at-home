package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"registry-hub/internal/storage"
	"strings"
	"time"
)

const EventArchiveBatchesPerCommit = 8

func CompactEventBatches(ctx context.Context, store storage.Store, date string, maxBytes int, retention time.Duration, now time.Time) (int, error) {
	entries, err := listEventBatchEntries(ctx, store, BatchPrefix+date+"/")
	if err != nil {
		return 0, err
	}
	return compactEventBatches(ctx, ctx, store, date, entries, maxBytes, retention, now)
}

func CompactEventBatchPage(ctx, releaseCtx context.Context, store storage.Store, date string, entries []storage.Entry, maxBytes int, retention time.Duration, now time.Time) (int, error) {
	if len(entries) > EventArchiveBatchesPerCommit {
		entries = entries[:EventArchiveBatchesPerCommit]
	}
	return compactEventBatches(ctx, releaseCtx, store, date, entries, maxBytes, retention, now)
}

func compactEventBatches(ctx, releaseCtx context.Context, store storage.Store, date string, entries []storage.Entry, maxBytes int, retention time.Duration, now time.Time) (int, error) {
	day, err := time.Parse("20060102", date)
	if err != nil || retention <= 0 || now.IsZero() {
		return 0, storage.ErrCorruptObject
	}
	end := day.Add(24 * time.Hour)
	quietBefore := now.Add(-EventArchiveQuietPeriod).UnixNano()
	if len(entries) == 0 || end.Add(EventArchiveQuietPeriod).After(now) || !end.Add(retention).After(now) ||
		entries[0].ModTime == 0 || entries[0].ModTime > quietBefore {
		return 0, nil
	}
	compacted := 0
	err = withEventDayLease(ctx, releaseCtx, store, date, func(locked context.Context) error {
		seals, err := readEventDaySeal(locked, store, date)
		if err != nil || eventRangeSealed(seals, day, end) {
			return err
		}
		manifest, version, err := ReadEventArchiveManifest(locked, store, date)
		if errors.Is(err, storage.ErrNotFound) {
			manifest, version, err = EventArchiveManifest{SchemaVersion: 1, Date: date, Revision: 1, UpdatedAt: now.UTC(), Archives: []EventArchiveObject{}, Batches: map[string]EventArchiveLocation{}}, "", nil
		}
		if err != nil {
			return err
		}
		room := eventArchiveManifestMaxEntries - len(manifest.Batches)
		items := make([]EventArchiveBatch, 0, min(len(entries), room))
		for _, entry := range entries {
			if len(items) == room || !strings.HasPrefix(entry.Key, BatchPrefix+date+"/") {
				break
			}
			if entry.ModTime == 0 || entry.ModTime > quietBefore {
				continue
			}
			id, ok := eventBatchIDFromKey(date, entry.Key)
			if !ok {
				return storage.ErrCorruptObject
			}
			if _, exists := manifest.Batches[id]; exists {
				continue
			}
			batch, current, err := ReadEventBatchObject(locked, store, date, id)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if !sameEventSourceEntry(current, entry) {
				return fmt.Errorf("batch listing changed for %s: %w", entry.Key, storage.ErrConditionFailed)
			}
			if eventBatchIntersectsSeal(batch, seals) {
				continue
			}
			items = append(items, EventArchiveBatch{
				Batch: batch, SourceVersion: current.Version, SourceModTime: current.ModTime,
				SourceSize: current.Size, ArchivedAt: now.UTC(),
			})
		}
		if len(items) == 0 {
			return nil
		}
		compacted, err = appendEventArchiveLocked(locked, store, manifest, version, items, maxBytes)
		return err
	})
	return compacted, err
}

func eventBatchIntersectsSeal(batch EventBatch, seals []EventTimeRange) bool {
	for _, event := range batch.Events {
		if eventInSealedRanges(event.OccurredAt, seals) {
			return true
		}
	}
	return false
}

// ReclaimArchivedEventBatchEntry handles one source already present in the sweep cursor.
func ReclaimArchivedEventBatchEntry(ctx context.Context, store storage.Store, date string, entry storage.Entry, now time.Time) (handled, deleted bool, err error) {
	id, valid := eventBatchIDFromKey(date, entry.Key)
	if !valid {
		return false, false, storage.ErrCorruptObject
	}
	manifest, _, err := ReadEventArchiveManifest(ctx, store, date)
	if errors.Is(err, storage.ErrNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	location, exists := manifest.Batches[id]
	if !exists || now.Before(location.ArchivedAt.Add(EventArchiveBatchGrace)) {
		return exists, false, nil
	}
	handled = true
	err = WithEventDayLease(ctx, store, date, func(locked context.Context) error {
		current, _, err := ReadEventArchiveManifest(locked, store, date)
		if err != nil {
			return err
		}
		observed, ok := current.Batches[id]
		if !ok || observed != location {
			return storage.ErrConditionFailed
		}
		actual, err := store.Head(locked, entry.Key)
		if err != nil {
			return err
		}
		if !sameEventSourceEntry(actual, entry) {
			return storage.ErrConditionFailed
		}
		if actual.Version != location.SourceVersion || actual.ModTime != location.SourceModTime || actual.Size != location.SourceSize {
			handled = false
			return nil
		}
		deleted, err = deleteEventArchiveVersion(locked, store, entry.Key, actual.Version)
		return err
	})
	return handled, deleted, err
}
