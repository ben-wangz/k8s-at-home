package diagnostics

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"time"
)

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
