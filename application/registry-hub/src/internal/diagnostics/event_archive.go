package diagnostics

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"strings"
	"time"
)

const (
	EventArchivePrefix             = "diagnostics/v2/event-archives/"
	EventArchiveDefaultMaxBytes    = 256 << 10
	EventArchiveMaxBytes           = 32 << 20
	EventArchiveManifestMaxBytes   = 4 << 20
	eventArchiveManifestMaxEntries = 4096
	EventArchiveBatchGrace         = 31 * time.Minute
	EventArchiveQuietPeriod        = time.Hour
)

type EventArchiveBatch struct {
	Batch         EventBatch `json:"batch"`
	SourceVersion string     `json:"sourceVersion"`
	SourceModTime int64      `json:"sourceModTime"`
	SourceSize    int64      `json:"sourceSize"`
	ArchivedAt    time.Time  `json:"archivedAt"`
}

type EventArchive struct {
	SchemaVersion int                 `json:"schemaVersion"`
	Date          string              `json:"date"`
	Generation    string              `json:"generation"`
	CreatedAt     time.Time           `json:"createdAt"`
	Batches       []EventArchiveBatch `json:"batches"`
}

type EventArchiveObject struct {
	Key       string    `json:"key"`
	Version   string    `json:"version"`
	SHA256    string    `json:"sha256"`
	Size      int64     `json:"size"`
	BatchIDs  []string  `json:"batchIDs"`
	CreatedAt time.Time `json:"createdAt"`
}

type EventArchiveLocation struct {
	ArchiveKey    string    `json:"archiveKey,omitempty"`
	ArchiveSHA256 string    `json:"archiveSHA256,omitempty"`
	ArchiveIndex  int       `json:"archiveIndex,omitempty"`
	ContentSHA256 string    `json:"contentSHA256,omitempty"`
	SourceVersion string    `json:"sourceVersion"`
	SourceModTime int64     `json:"sourceModTime"`
	SourceSize    int64     `json:"sourceSize"`
	ArchivedAt    time.Time `json:"archivedAt"`
	Deleted       bool      `json:"deleted,omitempty"`
}

type EventArchiveManifest struct {
	SchemaVersion int                             `json:"schemaVersion"`
	Date          string                          `json:"date"`
	Revision      uint64                          `json:"revision"`
	UpdatedAt     time.Time                       `json:"updatedAt"`
	Archives      []EventArchiveObject            `json:"archives"`
	Batches       map[string]EventArchiveLocation `json:"batches"`
}

type EventBatchReference struct {
	Date           string
	BatchID        string
	PhysicalKey    string
	ArchiveKey     string
	ArchiveVersion string
	ArchiveSHA256  string
	ArchiveIndex   int
}

func EventArchiveManifestKey(date string) string {
	return EventArchivePrefix + date + "/manifest.json"
}

func EventArchiveObjectPrefix(date string) string {
	return EventArchivePrefix + date + "/generations/"
}

func ReadEventArchiveManifest(ctx context.Context, store storage.Store, date string) (EventArchiveManifest, string, error) {
	if !validEventDate(date) {
		return EventArchiveManifest{}, "", storage.ErrCorruptObject
	}
	manifest, version, err := inventory.Read[EventArchiveManifest](ctx, store, EventArchiveManifestKey(date))
	if err != nil {
		return EventArchiveManifest{}, "", err
	}
	if err := VerifyEventArchiveManifest(manifest, date); err != nil {
		return EventArchiveManifest{}, "", err
	}
	return manifest, version, nil
}

func VerifyEventArchiveManifest(manifest EventArchiveManifest, date string) error {
	if manifest.SchemaVersion != 1 || manifest.Date != date || !validEventDate(date) || manifest.Revision == 0 ||
		manifest.UpdatedAt.IsZero() || manifest.Batches == nil ||
		len(manifest.Archives) > eventArchiveManifestMaxEntries || len(manifest.Batches) > eventArchiveManifestMaxEntries {
		return storage.ErrCorruptObject
	}
	archives := make(map[string]EventArchiveObject, len(manifest.Archives))
	for _, archive := range manifest.Archives {
		generation := strings.TrimSuffix(strings.TrimPrefix(archive.Key, EventArchiveObjectPrefix(date)), ".json")
		if archive.Key == "" || !strings.HasPrefix(archive.Key, EventArchiveObjectPrefix(date)) || !validArchiveGeneration(generation) || archive.Version == "" ||
			!validSHA256(archive.SHA256) || archive.Size <= 0 || archive.Size >= EventArchiveMaxBytes || archive.CreatedAt.IsZero() || len(archive.BatchIDs) == 0 {
			return storage.ErrCorruptObject
		}
		if _, exists := archives[archive.Key]; exists {
			return storage.ErrCorruptObject
		}
		archives[archive.Key] = archive
		seenIDs := map[string]struct{}{}
		for _, id := range archive.BatchIDs {
			if !validArchiveBatchID(id) {
				return storage.ErrCorruptObject
			}
			if _, exists := seenIDs[id]; exists {
				return storage.ErrCorruptObject
			}
			seenIDs[id] = struct{}{}
		}
	}
	for id, location := range manifest.Batches {
		if !validArchiveBatchID(id) || location.SourceVersion == "" || location.SourceModTime == 0 || location.SourceSize < 0 || location.ArchivedAt.IsZero() {
			return storage.ErrCorruptObject
		}
		if location.Deleted {
			if location.ArchiveKey != "" || location.ArchiveSHA256 != "" || location.ContentSHA256 != "" {
				return storage.ErrCorruptObject
			}
			continue
		}
		archive, exists := archives[location.ArchiveKey]
		if !exists || archive.SHA256 != location.ArchiveSHA256 || location.ArchiveIndex < 0 || location.ArchiveIndex >= len(archive.BatchIDs) ||
			archive.BatchIDs[location.ArchiveIndex] != id || !validSHA256(location.ContentSHA256) {
			return storage.ErrCorruptObject
		}
	}
	for _, archive := range manifest.Archives {
		for index, id := range archive.BatchIDs {
			location, exists := manifest.Batches[id]
			if !exists || location.Deleted || location.ArchiveKey != archive.Key || location.ArchiveIndex != index {
				return storage.ErrCorruptObject
			}
		}
	}
	data, err := json.Marshal(manifest)
	if err != nil || len(data) > EventArchiveManifestMaxBytes {
		return storage.ErrCorruptObject
	}
	return nil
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

func PutEventArchiveManifest(ctx context.Context, store storage.Store, manifest EventArchiveManifest, expectedVersion string) (string, error) {
	if manifest.Revision == 0 {
		manifest.Revision = 1
	}
	if manifest.UpdatedAt.IsZero() {
		manifest.UpdatedAt = time.Now().UTC()
	}
	if manifest.Batches == nil {
		manifest.Batches = map[string]EventArchiveLocation{}
	}
	if manifest.Archives == nil {
		manifest.Archives = []EventArchiveObject{}
	}
	if err := VerifyEventArchiveManifest(manifest, manifest.Date); err != nil {
		return "", err
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		return "", err
	}
	key := EventArchiveManifestKey(manifest.Date)
	if err := inventory.ValidateWriteGuard(ctx); err != nil {
		return "", err
	}
	_, err = store.Put(ctx, key, bytes.NewReader(data), int64(len(data)), storage.PutOptions{IfAbsent: expectedVersion == "", IfMatch: expectedVersion})
	if err != nil && !errors.Is(err, storage.ErrUnknownCommit) {
		return "", err
	}
	actual, version, readErr := inventory.Read[EventArchiveManifest](ctx, store, key)
	actualData, marshalErr := json.Marshal(actual)
	if readErr == nil && marshalErr == nil && bytes.Equal(actualData, data) {
		return version, nil
	}
	if err == nil {
		err = storage.ErrConditionFailed
	}
	return "", errors.Join(err, readErr, marshalErr)
}

type preparedEventArchive struct {
	ref  EventArchiveObject
	data []byte
}

func prepareEventArchive(date string, batches []EventArchiveBatch, createdAt time.Time, maxBytes int) (preparedEventArchive, error) {
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return preparedEventArchive{}, err
	}
	archive := EventArchive{SchemaVersion: 1, Date: date, Generation: hex.EncodeToString(nonce[:]), CreatedAt: createdAt, Batches: batches}
	data, err := json.Marshal(archive)
	if err != nil {
		return preparedEventArchive{}, err
	}
	if len(data) >= maxBytes || len(data) >= EventArchiveMaxBytes {
		return preparedEventArchive{}, storage.ErrUnavailable
	}
	ids := make([]string, len(batches))
	for index, item := range batches {
		ids[index] = item.Batch.ID
	}
	ref := EventArchiveObject{
		Key:    EventArchiveObjectPrefix(date) + archive.Generation + ".json",
		SHA256: sha256Hex(data), Size: int64(len(data)), BatchIDs: ids, CreatedAt: createdAt,
	}
	return preparedEventArchive{ref: ref, data: data}, nil
}

func writeEventArchive(ctx context.Context, store storage.Store, date string, pending preparedEventArchive) (string, error) {
	key, data := pending.ref.Key, pending.data
	if err := inventory.ValidateWriteGuard(ctx); err != nil {
		return "", err
	}
	entry, err := store.Put(ctx, key, bytes.NewReader(data), int64(len(data)), storage.PutOptions{IfAbsent: true})
	if err != nil {
		if !errors.Is(err, storage.ErrUnknownCommit) && !errors.Is(err, storage.ErrAlreadyExists) && !errors.Is(err, storage.ErrConditionFailed) {
			return "", err
		}
		current, headErr := store.Head(ctx, key)
		if headErr != nil {
			return "", errors.Join(err, headErr)
		}
		actual, _, readErr := inventory.Read[json.RawMessage](ctx, store, key)
		if readErr != nil || !bytes.Equal(actual, data) {
			return "", errors.Join(err, readErr, storage.ErrConditionFailed)
		}
		entry = current
	}
	if entry.Version == "" || entry.Size != int64(len(data)) {
		return "", storage.ErrCorruptObject
	}
	if _, _, err := readEventArchive(ctx, store, key, entry.Version, pending.ref.SHA256, date); err != nil {
		return "", err
	}
	return entry.Version, nil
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

func EventArchiveGenerationDate(key string) (string, bool) {
	date, ok := EventArchiveDate(key)
	if !ok {
		return "", false
	}
	name, prefixed := strings.CutPrefix(key, EventArchiveObjectPrefix(date))
	generation, suffixed := strings.CutSuffix(name, ".json")
	return date, prefixed && suffixed && validArchiveGeneration(generation)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validSHA256(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func validArchiveBatchID(value string) bool {
	return len(value) == sha256.Size*2 && validSHA256(value)
}

func validArchiveGeneration(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 12
}

func archiveManifestObject(manifest EventArchiveManifest, key string) EventArchiveObject {
	for _, archive := range manifest.Archives {
		if archive.Key == key {
			return archive
		}
	}
	return EventArchiveObject{}
}
