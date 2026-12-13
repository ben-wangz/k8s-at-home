package dbstate

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
	"registry-hub/internal/storage"
)

const MaxRecordBytes = 64 << 20

var entryColumns = []string{"key", "version", "mod_time", "size", "metadata_fingerprint"}

type record struct {
	Key                 []byte `gorm:"primaryKey"`
	Version             string `gorm:"not null"`
	ModTime             int64  `gorm:"not null"`
	Size                int64  `gorm:"not null"`
	Body                []byte `gorm:"not null"`
	MetadataFingerprint string `gorm:"not null"`
}

func (record) TableName() string { return "registry_hub_state_objects" }

func (r record) entry() storage.Entry {
	return storage.Entry{Key: string(r.Key), Version: r.Version, ModTime: r.ModTime, Size: r.Size, MetadataFingerprint: r.MetadataFingerprint}
}

type Store struct {
	db *gorm.DB
}

func (s *Store) read(ctx context.Context, key, version string, metadata bool) (record, error) {
	var row record
	if !validKey(key) {
		return row, storage.ErrInvalidKey
	}
	query := s.db.WithContext(ctx).Where(clause.Eq{Column: "key", Value: []byte(key)})
	if metadata {
		query = query.Select(entryColumns)
	}
	if err := query.Take(&row).Error; err != nil {
		return row, databaseError(ctx, err, false)
	}
	if version != "" && row.Version != version {
		return row, storage.ErrConditionFailed
	}
	return row, nil
}

func (s *Store) Get(ctx context.Context, key string) (storage.Object, error) {
	return s.GetIfMatch(ctx, key, "")
}

func (s *Store) GetIfMatch(ctx context.Context, key, version string) (storage.Object, error) {
	row, err := s.read(ctx, key, version, false)
	if err != nil {
		return storage.Object{}, err
	}
	if row.Size != int64(len(row.Body)) {
		return storage.Object{}, storage.ErrCorruptObject
	}
	return storage.Object{Body: io.NopCloser(bytes.NewReader(row.Body)), Size: row.Size, Version: row.Version, ModTime: row.ModTime}, nil
}

func (s *Store) Head(ctx context.Context, key string) (storage.Entry, error) {
	row, err := s.read(ctx, key, "", true)
	return row.entry(), err
}

func (s *Store) Fingerprint(ctx context.Context, key string) (storage.Entry, string, error) {
	entry, err := s.Head(ctx, key)
	if entry.MetadataFingerprint != "" {
		return entry, entry.MetadataFingerprint, err
	}
	return entry, entry.Version, err
}

func (s *Store) Put(ctx context.Context, key string, body io.Reader, size int64, options storage.PutOptions) (storage.Entry, error) {
	if !validKey(key) {
		return storage.Entry{}, storage.ErrInvalidKey
	}
	if options.IfAbsent && options.IfMatch != "" {
		return storage.Entry{}, storage.ErrConditionFailed
	}
	data, err := readBody(ctx, body, size)
	if err != nil {
		return storage.Entry{}, err
	}
	var revision [16]byte
	if _, err := rand.Read(revision[:]); err != nil {
		return storage.Entry{}, err
	}
	row := record{Key: []byte(key), Version: "db:" + hex.EncodeToString(revision[:]), ModTime: time.Now().UnixNano(), Size: size, Body: data}
	if options.Capacity != nil {
		err = s.writeWithCapacity(ctx, &row, options)
	} else {
		err = s.write(ctx, &row, options)
	}
	if err != nil {
		return storage.Entry{}, err
	}
	return row.entry(), nil
}

func (s *Store) write(ctx context.Context, row *record, options storage.PutOptions) error {
	query := s.db.WithContext(ctx)
	if options.IfMatch != "" {
		result := query.Model(&record{}).Where(clause.Eq{Column: "key", Value: row.Key}).
			Where(clause.Eq{Column: "version", Value: options.IfMatch}).
			Updates(map[string]any{"version": row.Version, "mod_time": row.ModTime, "size": row.Size, "body": row.Body, "metadata_fingerprint": row.MetadataFingerprint})
		if result.Error != nil {
			return databaseError(ctx, result.Error, true)
		}
		if result.RowsAffected == 0 {
			return storage.ErrConditionFailed
		}
		return nil
	}
	conflict := clause.OnConflict{Columns: []clause.Column{{Name: "key"}}, DoNothing: options.IfAbsent}
	if !options.IfAbsent {
		conflict.DoUpdates = clause.AssignmentColumns([]string{"version", "mod_time", "size", "body", "metadata_fingerprint"})
	}
	result := query.Clauses(conflict).Create(row)
	if result.Error != nil {
		return databaseError(ctx, result.Error, true)
	}
	if result.RowsAffected == 0 {
		return storage.ErrAlreadyExists
	}
	return nil
}

func (s *Store) Delete(ctx context.Context, key string) error {
	return s.DeleteIfMatch(ctx, key, "")
}

func (s *Store) DeleteIfMatch(ctx context.Context, key, version string) error {
	if !validKey(key) {
		return storage.ErrInvalidKey
	}
	query := s.db.WithContext(ctx).Where(clause.Eq{Column: "key", Value: []byte(key)})
	if version != "" {
		query = query.Where(clause.Eq{Column: "version", Value: version})
	}
	result := query.Delete(&record{})
	if result.Error != nil {
		return databaseError(ctx, result.Error, true)
	}
	if version != "" && result.RowsAffected == 0 {
		if _, err := s.Head(ctx, key); err != nil {
			return err
		}
		return storage.ErrConditionFailed
	}
	return nil
}

func (s *Store) Close() error {
	pool, err := s.db.DB()
	if err != nil {
		return err
	}
	return pool.Close()
}

func validKey(key string) bool {
	if key == "" || len(key) > 1024 || strings.ContainsAny(key, "\\\x00\r\n") {
		return false
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func readBody(ctx context.Context, body io.Reader, size int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if size < 0 || size > MaxRecordBytes {
		return nil, storage.ErrCorruptObject
	}
	data, err := io.ReadAll(io.LimitReader(body, size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != size {
		return nil, storage.ErrCorruptObject
	}
	return data, ctx.Err()
}

func databaseError(ctx context.Context, err error, write bool) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return storage.ErrNotFound
	}
	if ctx.Err() != nil {
		if write {
			return errors.Join(storage.ErrUnknownCommit, ctx.Err())
		}
		return ctx.Err()
	}
	var postgres *pgconn.PgError
	if errors.As(err, &postgres) {
		switch postgres.Code {
		case "42501", "25006":
			return storage.ErrPermissionDenied
		case "40001", "40P01", "55P03", "53100":
			return storage.ErrUnavailable
		case "57014":
			return storage.ErrTimeout
		case "XX001", "XX002", "23502":
			return storage.ErrCorruptObject
		}
	}
	var local *sqlite.Error
	if errors.As(err, &local) {
		switch local.Code() & 0xff {
		case sqlite3.SQLITE_PERM, sqlite3.SQLITE_READONLY, sqlite3.SQLITE_AUTH:
			return storage.ErrPermissionDenied
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED, sqlite3.SQLITE_FULL:
			return storage.ErrUnavailable
		case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB, sqlite3.SQLITE_CONSTRAINT:
			return storage.ErrCorruptObject
		}
	}
	if write && !pgconn.SafeToRetry(err) {
		return storage.ErrUnknownCommit
	}
	return storage.ErrUnavailable
}
