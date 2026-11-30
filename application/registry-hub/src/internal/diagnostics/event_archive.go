package diagnostics

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
