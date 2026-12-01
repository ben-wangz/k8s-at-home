package dbstate

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm/clause"
	"registry-hub/internal/storage"
)

type ImportResult struct {
	Objects int64
	Bytes   int64
}

func (s *Store) Import(ctx context.Context, source storage.Store, binding string, include func(string) bool) (ImportResult, error) {
	if err := s.createActivation(ctx, binding, "importing"); err != nil && !errors.Is(err, storage.ErrAlreadyExists) {
		return ImportResult{}, err
	}
	phase, err := s.Activation(ctx, binding)
	if err != nil {
		return ImportResult{}, err
	}
	if phase == "imported" {
		return ImportResult{}, errors.New("destination already holds an activated import")
	}
	if phase != "importing" {
		return ImportResult{}, errors.New("destination database has already been activated")
	}
	imported, err := s.copyPass(ctx, source, include, true)
	if err != nil {
		return imported, err
	}
	verified, err := s.copyPass(ctx, source, include, false)
	if err != nil {
		return verified, err
	}
	count, err := s.count(ctx)
	if err != nil {
		return verified, err
	}
	if verified != imported || count != verified.Objects || count == 0 {
		return verified, errors.New("state import counts differ between source and destination")
	}
	result := s.db.WithContext(ctx).Model(&control{}).Where(&control{Name: "activation", Binding: binding, Phase: "importing"}).
		UpdateColumn("phase", "imported")
	if result.Error != nil {
		return verified, databaseError(ctx, result.Error, true)
	}
	if result.RowsAffected != 1 {
		return verified, storage.ErrConditionFailed
	}
	return verified, nil
}

func (s *Store) copyPass(ctx context.Context, source storage.Store, include func(string) bool, copyRows bool) (ImportResult, error) {
	var result ImportResult
	token := ""
	for {
		entries, next, err := storage.Scan(ctx, source, "", token, 256)
		if err != nil {
			return result, err
		}
		for _, entry := range entries {
			if !include(entry.Key) {
				continue
			}
			if err := s.copyRecord(ctx, source, entry, copyRows); err != nil {
				return result, fmt.Errorf("state import at object %d: %w", result.Objects+1, err)
			}
			result.Objects++
			result.Bytes += entry.Size
		}
		if next == "" {
			return result, nil
		}
		if token == next {
			return result, storage.ErrUnavailable
		}
		token = next
	}
}

func (s *Store) copyRecord(ctx context.Context, source storage.Store, entry storage.Entry, copyRow bool) error {
	if !validKey(entry.Key) || entry.Size < 0 || entry.Size > MaxRecordBytes {
		return storage.ErrCorruptObject
	}
	object, err := storage.GetIfMatch(ctx, source, entry.Key, entry.Version)
	if err != nil {
		return err
	}
	defer object.Body.Close()
	if object.Version == "" || entry.Version != "" && object.Version != entry.Version ||
		object.Size != entry.Size || object.ModTime != entry.ModTime {
		return storage.ErrConditionFailed
	}
	data, err := readBody(ctx, object.Body, object.Size)
	if err != nil {
		return err
	}
	row := record{Key: []byte(entry.Key), Version: object.Version, ModTime: object.ModTime, Size: object.Size, Body: data, MetadataFingerprint: entry.MetadataFingerprint}
	if copyRow {
		result := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
		if result.Error != nil {
			return databaseError(ctx, result.Error, true)
		}
		if result.RowsAffected == 1 {
			return nil
		}
	}
	existing, err := s.read(ctx, entry.Key, row.Version, false)
	if err != nil {
		return err
	}
	if existing.ModTime != row.ModTime || existing.Size != row.Size || existing.MetadataFingerprint != row.MetadataFingerprint || !bytes.Equal(existing.Body, row.Body) {
		return storage.ErrConditionFailed
	}
	return nil
}
