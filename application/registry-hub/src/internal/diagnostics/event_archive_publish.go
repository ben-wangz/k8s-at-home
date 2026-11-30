package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"sort"
	"strings"
	"time"
)

func appendEventArchiveLocked(ctx context.Context, store storage.Store, manifest EventArchiveManifest, manifestVersion string, batches []EventArchiveBatch, maxBytes int) (int, error) {
	if maxBytes < BatchMaxBytes+1024 || maxBytes > EventArchiveMaxBytes {
		return 0, storage.ErrCorruptObject
	}
	sort.Slice(batches, func(i, j int) bool { return batches[i].Batch.ID < batches[j].Batch.ID })
	pending, count, err := planEventArchivePublication(&manifest, batches, maxBytes, true)
	if err != nil || count == 0 {
		return 0, err
	}
	if err := writePreparedEventArchives(ctx, store, &manifest, pending); err != nil {
		return 0, err
	}
	for _, item := range batches[:count] {
		key := EventBatchKey(manifest.Date, item.Batch.ID)
		source, err := store.Head(ctx, key)
		if err != nil {
			return 0, err
		}
		if source.Version != item.SourceVersion || source.ModTime != item.SourceModTime || source.Size != item.SourceSize {
			return 0, fmt.Errorf("batch source changed for %s: %w", key, storage.ErrConditionFailed)
		}
	}
	if _, err := PutEventArchiveManifest(ctx, store, manifest, manifestVersion); err != nil {
		return 0, err
	}
	return count, nil
}

const eventArchiveVersionReserve = 128

func planEventArchivePublication(manifest *EventArchiveManifest, batches []EventArchiveBatch, maxBytes int, allowPartial bool) ([]preparedEventArchive, int, error) {
	manifest.Revision++
	manifest.UpdatedAt = time.Now().UTC()
	chunks, err := splitEventArchiveBatches(batches, manifest.Date, manifest.UpdatedAt, maxBytes)
	if err != nil {
		return nil, 0, err
	}
	pending := make([]preparedEventArchive, 0, len(chunks))
	count := 0
	for _, chunk := range chunks {
		archive, taken, err := stageEventArchive(manifest, chunk, maxBytes, allowPartial)
		if err != nil {
			return nil, 0, err
		}
		if taken > 0 {
			pending = append(pending, archive)
			count += taken
		}
		if taken < len(chunk) {
			break
		}
	}
	if !allowPartial {
		data, err := json.Marshal(manifest)
		if err != nil {
			return nil, 0, err
		}
		if len(data) > EventArchiveManifestMaxBytes {
			return nil, 0, fmt.Errorf("event archive rewrite exceeds the daily manifest limit: %w", storage.ErrUnavailable)
		}
	}
	return pending, count, nil
}

func stageEventArchive(manifest *EventArchiveManifest, chunk []EventArchiveBatch, maxBytes int, allowPartial bool) (preparedEventArchive, int, error) {
	for len(chunk) > 0 {
		archive, err := prepareEventArchive(manifest.Date, chunk, manifest.UpdatedAt, maxBytes)
		if err != nil {
			return preparedEventArchive{}, 0, err
		}
		// The store supplies the ETag or filesystem version after PUT.
		archive.ref.Version = strings.Repeat("0", eventArchiveVersionReserve)
		manifest.Archives = append(manifest.Archives, archive.ref)
		for index, item := range chunk {
			id := item.Batch.ID
			location, exists := manifest.Batches[id]
			if !exists {
				location = EventArchiveLocation{
					ContentSHA256: item.Batch.ContentSHA256, SourceVersion: item.SourceVersion,
					SourceModTime: item.SourceModTime, SourceSize: item.SourceSize, ArchivedAt: item.ArchivedAt,
				}
			}
			location.ArchiveKey, location.ArchiveSHA256, location.ArchiveIndex = archive.ref.Key, archive.ref.SHA256, index
			manifest.Batches[id] = location
		}
		if !allowPartial {
			return archive, len(chunk), nil
		}
		data, err := json.Marshal(manifest)
		if err != nil {
			return preparedEventArchive{}, 0, err
		}
		if len(data) <= EventArchiveManifestMaxBytes {
			return archive, len(chunk), nil
		}
		manifest.Archives = manifest.Archives[:len(manifest.Archives)-1]
		for _, item := range chunk {
			delete(manifest.Batches, item.Batch.ID)
		}
		chunk = chunk[:len(chunk)-1]
	}
	return preparedEventArchive{}, 0, nil
}

func writePreparedEventArchives(ctx context.Context, store storage.Store, manifest *EventArchiveManifest, pending []preparedEventArchive) error {
	first := len(manifest.Archives) - len(pending)
	for i, archive := range pending {
		version, err := writeEventArchive(ctx, store, manifest.Date, archive)
		if err != nil {
			return err
		}
		manifest.Archives[first+i].Version = version
	}
	data, err := json.Marshal(manifest)
	if err != nil || len(data) <= EventArchiveManifestMaxBytes {
		return err
	}
	// No manifest PUT has occurred, so only these unpublished versions can be removed.
	err = fmt.Errorf("event archive object versions exceeded the remaining daily manifest space: %w", storage.ErrUnavailable)
	for _, ref := range manifest.Archives[first:] {
		_, deleteErr := deleteEventArchiveVersion(ctx, store, ref.Key, ref.Version)
		err = errors.Join(err, deleteErr)
	}
	return err
}

func ReadArchivedEventBatch(ctx context.Context, store storage.Store, date, id string) (EventBatch, bool, error) {
	manifest, _, err := ReadEventArchiveManifest(ctx, store, date)
	if errors.Is(err, storage.ErrNotFound) {
		return EventBatch{}, false, nil
	}
	if err != nil {
		return EventBatch{}, false, err
	}
	location, ok := manifest.Batches[id]
	if !ok {
		return EventBatch{}, false, nil
	}
	if location.Deleted {
		return EventBatch{}, true, ErrBatchHistoryExpired
	}
	archive, _, err := readEventArchive(ctx, store, location.ArchiveKey, archiveManifestObject(manifest, location.ArchiveKey).Version, location.ArchiveSHA256, date)
	if err != nil {
		return EventBatch{}, true, err
	}
	if location.ArchiveIndex < 0 || location.ArchiveIndex >= len(archive.Batches) {
		return EventBatch{}, true, storage.ErrCorruptObject
	}
	batch := archive.Batches[location.ArchiveIndex].Batch
	if batch.ID != id || batch.ContentSHA256 != location.ContentSHA256 {
		return EventBatch{}, true, storage.ErrCorruptObject
	}
	return batch, true, nil
}

func ReadEventBatchObject(ctx context.Context, store storage.Store, date, id string) (EventBatch, storage.Entry, error) {
	key := EventBatchKey(date, id)
	batch, version, err := inventory.Read[EventBatch](ctx, store, key)
	if err != nil {
		return EventBatch{}, storage.Entry{}, err
	}
	if err := VerifyEventBatch(batch, key); err != nil {
		return EventBatch{}, storage.Entry{}, err
	}
	entry, err := store.Head(ctx, key)
	if err != nil {
		return EventBatch{}, storage.Entry{}, err
	}
	if version != entry.Version {
		return EventBatch{}, storage.Entry{}, storage.ErrConditionFailed
	}
	return batch, entry, nil
}

func splitEventArchiveBatches(items []EventArchiveBatch, date string, createdAt time.Time, maxBytes int) ([][]EventArchiveBatch, error) {
	header, err := json.Marshal(EventArchive{
		SchemaVersion: 1, Date: date, Generation: "000000000000000000000000", CreatedAt: createdAt, Batches: []EventArchiveBatch{},
	})
	if err != nil {
		return nil, err
	}
	var chunks [][]EventArchiveBatch
	start, size := 0, len(header)
	for i, item := range items {
		data, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		if len(header)+len(data) >= maxBytes {
			return nil, storage.ErrUnavailable
		}
		if i > start && size+1+len(data) >= maxBytes {
			chunks = append(chunks, items[start:i])
			start, size = i, len(header)
		}
		if i > start {
			size++
		}
		size += len(data)
	}
	if start < len(items) {
		chunks = append(chunks, items[start:])
	}
	return chunks, nil
}
