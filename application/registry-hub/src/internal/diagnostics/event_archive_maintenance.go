package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"slices"
	"strings"
	"time"
)

type EventArchiveRewrite struct {
	Batches int64
	Bytes   int64
}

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

func RewriteEventArchiveGeneration(ctx, releaseCtx context.Context, store storage.Store, source storage.Entry, ids []string, maxBytes int) (EventArchiveRewrite, error) {
	date, valid := EventArchiveGenerationDate(source.Key)
	if !valid || source.Version == "" || len(ids) == 0 || maxBytes < BatchMaxBytes+1024 || maxBytes > EventArchiveMaxBytes {
		return EventArchiveRewrite{}, storage.ErrCorruptObject
	}
	var result EventArchiveRewrite
	err := withEventDayLease(ctx, releaseCtx, store, date, func(locked context.Context) error {
		var err error
		result, err = rewriteEventArchiveGenerationLocked(locked, store, date, source, ids, maxBytes)
		return err
	})
	return result, err
}

func rewriteEventArchiveGenerationLocked(ctx context.Context, store storage.Store, date string, source storage.Entry, ids []string, maxBytes int) (EventArchiveRewrite, error) {
	manifest, version, err := ReadEventArchiveManifest(ctx, store, date)
	if err != nil {
		return EventArchiveRewrite{}, err
	}
	selected := make(map[string]struct{}, len(ids))
	var result EventArchiveRewrite
	active := 0
	for _, id := range ids {
		location, ok := manifest.Batches[id]
		if !ok || !location.Deleted && location.ArchiveKey != source.Key {
			return EventArchiveRewrite{}, storage.ErrConditionFailed
		}
		if _, duplicate := selected[id]; duplicate {
			return EventArchiveRewrite{}, storage.ErrCorruptObject
		}
		selected[id] = struct{}{}
		result.Batches++
		result.Bytes += location.SourceSize
		if !location.Deleted {
			active++
		}
	}
	if active == 0 {
		return result, nil
	}
	archive, items, err := ReadEventArchiveGeneration(ctx, store, manifest, source.Key)
	if err != nil {
		return EventArchiveRewrite{}, err
	}
	if archive.Version != source.Version {
		return EventArchiveRewrite{}, storage.ErrConditionFailed
	}
	kept := make([]EventArchiveBatch, 0, len(items))
	for _, item := range items {
		id := item.Batch.ID
		if _, remove := selected[id]; !remove {
			kept = append(kept, item)
			continue
		}
		location := manifest.Batches[id]
		location.ArchiveKey, location.ArchiveSHA256, location.ContentSHA256 = "", "", ""
		location.ArchiveIndex, location.Deleted = 0, true
		manifest.Batches[id] = location
	}
	manifest.Archives = slices.DeleteFunc(manifest.Archives, func(object EventArchiveObject) bool { return object.Key == source.Key })
	pending, _, err := planEventArchivePublication(&manifest, kept, maxBytes, false)
	if err != nil {
		return EventArchiveRewrite{}, err
	}
	if err := writePreparedEventArchives(ctx, store, &manifest, pending); err != nil {
		return EventArchiveRewrite{}, err
	}
	if _, err := PutEventArchiveManifest(ctx, store, manifest, version); err != nil {
		return EventArchiveRewrite{}, err
	}
	return result, nil
}

func deleteEventArchiveVersion(ctx context.Context, store storage.Store, key, version string) (bool, error) {
	if err := inventory.ValidateWriteGuard(ctx); err != nil {
		return false, err
	}
	err := store.DeleteIfMatch(ctx, key, version)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if errors.Is(err, storage.ErrUnknownCommit) {
		current, headErr := store.Head(ctx, key)
		if errors.Is(headErr, storage.ErrNotFound) {
			return true, nil
		}
		if headErr != nil {
			return false, errors.Join(err, headErr)
		}
		if current.Version != version {
			return false, storage.ErrConditionFailed
		}
	}
	return err == nil, err
}

func EventArchiveDate(key string) (string, bool) {
	relative := strings.TrimPrefix(key, EventArchivePrefix)
	if relative == key {
		return "", false
	}
	date, child, ok := strings.Cut(relative, "/")
	return date, ok && validEventDate(date) && (child == "manifest.json" || strings.HasPrefix(child, "generations/"))
}

func ReclaimOrphanEventArchive(ctx context.Context, store storage.Store, entry storage.Entry, now time.Time) (bool, error) {
	date, valid := EventArchiveDate(entry.Key)
	generation := strings.TrimSuffix(strings.TrimPrefix(entry.Key, EventArchiveObjectPrefix(date)), ".json")
	if !valid || !strings.HasPrefix(entry.Key, EventArchiveObjectPrefix(date)) || !validArchiveGeneration(generation) || entry.ModTime == 0 ||
		now.Sub(time.Unix(0, entry.ModTime)) < EventArchiveBatchGrace {
		return false, nil
	}
	deleted := false
	err := WithEventDayLease(ctx, store, date, func(locked context.Context) error {
		var err error
		deleted, err = reclaimOrphanEventArchiveLocked(locked, store, date, entry, now)
		return err
	})
	return deleted, err
}

func reclaimOrphanEventArchiveLocked(ctx context.Context, store storage.Store, date string, entry storage.Entry, now time.Time) (bool, error) {
	manifest, _, err := ReadEventArchiveManifest(ctx, store, date)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	if err == nil && archiveManifestObject(manifest, entry.Key).Key != "" {
		return false, nil
	}
	if err == nil && now.Before(manifest.UpdatedAt.Add(EventArchiveBatchGrace)) {
		return false, nil
	}
	current, err := store.Head(ctx, entry.Key)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !sameEventSourceEntry(current, entry) {
		return false, storage.ErrConditionFailed
	}
	return deleteEventArchiveVersion(ctx, store, entry.Key, current.Version)
}

func sameEventSourceEntry(current, observed storage.Entry) bool {
	if current.Version != "" && observed.Version != "" {
		return current.Version == observed.Version
	}
	if current.MetadataFingerprint != "" && observed.MetadataFingerprint != "" {
		return current.MetadataFingerprint == observed.MetadataFingerprint
	}
	return current.ModTime == observed.ModTime && current.Size == observed.Size
}

func EventArchiveDateManifestKey(key string) (string, bool) {
	date, ok := EventArchiveDate(key)
	return date, ok && key == EventArchiveManifestKey(date)
}

func ExpireEventArchiveDate(ctx context.Context, store storage.Store, date string, retention time.Duration, now time.Time) (bool, error) {
	if !validEventDate(date) || retention <= 0 || now.IsZero() {
		return false, storage.ErrCorruptObject
	}
	sealed, err := SealExpiredEventDay(ctx, store, date, retention, now)
	if err != nil || !sealed {
		return false, err
	}
	expired := false
	err = WithEventDayLease(ctx, store, date, func(locked context.Context) error {
		manifest, version, readErr := ReadEventArchiveManifest(locked, store, date)
		if errors.Is(readErr, storage.ErrNotFound) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		if len(manifest.Archives) > 0 {
			return retireExpiredEventArchives(locked, store, manifest, version, retention, now)
		}
		for _, prefix := range []string{BatchPrefix + date + "/", EventArchiveObjectPrefix(date)} {
			entries, next, err := storage.Scan(locked, store, prefix, "", 1)
			if err != nil || len(entries) > 0 || next != "" {
				return err
			}
		}
		var err error
		expired, err = deleteEventArchiveVersion(locked, store, EventArchiveManifestKey(date), version)
		return err
	})
	return expired, err
}

func retireExpiredEventArchives(ctx context.Context, store storage.Store, manifest EventArchiveManifest, version string, retention time.Duration, now time.Time) error {
	kept := make([]EventArchiveObject, 0, len(manifest.Archives))
	for _, archive := range manifest.Archives {
		if !eventArchiveExpired(archive, manifest.Batches, retention, now) {
			kept = append(kept, archive)
			continue
		}
		for _, id := range archive.BatchIDs {
			location := manifest.Batches[id]
			location.ArchiveKey, location.ArchiveSHA256, location.ContentSHA256 = "", "", ""
			location.ArchiveIndex, location.Deleted = 0, true
			manifest.Batches[id] = location
		}
	}
	if len(kept) == len(manifest.Archives) {
		return nil
	}
	manifest.Archives = kept
	manifest.Revision++
	manifest.UpdatedAt = now.UTC()
	_, err := PutEventArchiveManifest(ctx, store, manifest, version)
	return err
}

func eventArchiveExpired(archive EventArchiveObject, locations map[string]EventArchiveLocation, retention time.Duration, now time.Time) bool {
	for _, id := range archive.BatchIDs {
		location := locations[id]
		if now.Before(location.ArchivedAt.Add(EventArchiveBatchGrace)) || now.Sub(time.Unix(0, location.SourceModTime)) < retention {
			return false
		}
	}
	return true
}
