package diagnostics

import (
	"context"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"strings"
	"time"
)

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
