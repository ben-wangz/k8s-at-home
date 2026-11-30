package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"strings"
)

type EventBatchReference struct {
	Date           string
	BatchID        string
	PhysicalKey    string
	ArchiveKey     string
	ArchiveVersion string
	ArchiveSHA256  string
	ArchiveIndex   int
}

func ReadEventBatchReference(ctx context.Context, store storage.Store, date string, ref EventBatchReference) (EventBatch, error) {
	key := ref.PhysicalKey
	if ref.ArchiveKey != "" {
		archive, _, err := readEventArchive(ctx, store, ref.ArchiveKey, ref.ArchiveVersion, ref.ArchiveSHA256, date)
		if err != nil {
			return EventBatch{}, err
		}
		if ref.ArchiveIndex < 0 || ref.ArchiveIndex >= len(archive.Batches) {
			return EventBatch{}, storage.ErrCorruptObject
		}
		batch := archive.Batches[ref.ArchiveIndex].Batch
		if batch.ID != ref.BatchID || VerifyEventBatch(batch, EventBatchKey(date, batch.ID)) != nil {
			return EventBatch{}, storage.ErrCorruptObject
		}
		return batch, nil
	}
	if key == "" {
		return EventBatch{}, storage.ErrCorruptObject
	}
	batch, _, err := inventory.Read[EventBatch](ctx, store, key)
	if err != nil {
		return EventBatch{}, err
	}
	if err := VerifyEventBatch(batch, key); err != nil || batch.ID != ref.BatchID {
		return EventBatch{}, storage.ErrCorruptObject
	}
	return batch, nil
}

func listEventBatchEntries(ctx context.Context, store storage.Store, prefix string) ([]storage.Entry, error) {
	entries := make([]storage.Entry, 0, BatchDailyCountLimit)
	token := ""
	for {
		page, next, err := storage.Scan(ctx, store, prefix, token, 128)
		if err != nil {
			return nil, err
		}
		entries = append(entries, page...)
		if len(entries) > 4096 {
			return nil, storage.ErrUnavailable
		}
		if next == "" {
			return entries, nil
		}
		token = next
	}
}

func eventBatchIDFromKey(date, key string) (string, bool) {
	name := strings.TrimPrefix(key, BatchPrefix+date+"/")
	if name == key {
		return "", false
	}
	id, ok := strings.CutSuffix(name, ".json")
	return id, ok && !strings.Contains(id, "/") && validArchiveBatchID(id)
}

func readEventArchive(ctx context.Context, store storage.Store, key, expectedVersion, expectedSHA, date string) (EventArchive, string, error) {
	object, err := store.Get(ctx, key)
	if err != nil {
		return EventArchive{}, "", err
	}
	data, readErr := io.ReadAll(io.LimitReader(object.Body, EventArchiveMaxBytes))
	readErr = errors.Join(readErr, object.Body.Close())
	if readErr != nil {
		return EventArchive{}, "", readErr
	}
	if len(data) >= EventArchiveMaxBytes || sha256Hex(data) != expectedSHA || expectedVersion != "" && object.Version != expectedVersion {
		return EventArchive{}, "", storage.ErrCorruptObject
	}
	if object.Size > 0 && int64(len(data)) != object.Size {
		return EventArchive{}, "", storage.ErrCorruptObject
	}
	var archive EventArchive
	generation := strings.TrimSuffix(strings.TrimPrefix(key, EventArchiveObjectPrefix(date)), ".json")
	if err := json.Unmarshal(data, &archive); err != nil || archive.SchemaVersion != 1 || archive.Date != date || archive.Generation == "" ||
		archive.Generation != generation || !validArchiveGeneration(generation) || archive.CreatedAt.IsZero() || len(archive.Batches) == 0 {
		return EventArchive{}, "", storage.ErrCorruptObject
	}
	for _, item := range archive.Batches {
		if item.Batch.Date != date || item.SourceVersion == "" || item.SourceModTime == 0 || item.SourceSize <= 0 || item.ArchivedAt.IsZero() || VerifyEventBatch(item.Batch, EventBatchKey(date, item.Batch.ID)) != nil {
			return EventArchive{}, "", storage.ErrCorruptObject
		}
	}
	return archive, object.Version, nil
}

func ReadEventArchiveGeneration(ctx context.Context, store storage.Store, manifest EventArchiveManifest, key string) (EventArchiveObject, []EventArchiveBatch, error) {
	ref := archiveManifestObject(manifest, key)
	if ref.Key == "" {
		return EventArchiveObject{}, nil, storage.ErrNotFound
	}
	archive, _, err := readEventArchive(ctx, store, ref.Key, ref.Version, ref.SHA256, manifest.Date)
	if err != nil {
		return ref, nil, err
	}
	if len(archive.Batches) != len(ref.BatchIDs) {
		return EventArchiveObject{}, nil, storage.ErrCorruptObject
	}
	for index, item := range archive.Batches {
		location := manifest.Batches[ref.BatchIDs[index]]
		if item.Batch.ID != ref.BatchIDs[index] || item.Batch.ContentSHA256 != location.ContentSHA256 {
			return EventArchiveObject{}, nil, storage.ErrCorruptObject
		}
	}
	return ref, archive.Batches, nil
}
