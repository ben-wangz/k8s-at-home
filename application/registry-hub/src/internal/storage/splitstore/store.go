package splitstore

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
)

type Store struct {
	state   *dbstate.Store
	payload storage.Store
}

func New(state *dbstate.Store, payload storage.Store) *Store {
	return &Store{state: state, payload: payload}
}

func (s *Store) CheckPayload(ctx context.Context) error {
	_, _, err := storage.Scan(ctx, s.payload, "", "", 1)
	return err
}

var payloadPatterns = [][]string{
	{"cache", "objects", "", "data"},
	{"cache", "objects", "", "staging", "*"},
	{"downloads", "v1", "", "sessions", "", "chunks", "*"},
}

func IsPayload(key string) bool {
	return matchPayload(key, false)
}

func matchPayload(key string, prefix bool) bool {
	parts := strings.Split(key, "/")
	for _, pattern := range payloadPatterns {
		if matchPattern(parts, pattern, prefix) {
			return true
		}
	}
	return false
}

func matchPattern(parts, pattern []string, prefix bool) bool {
	for i, literal := range pattern {
		if i == len(parts) {
			return prefix
		}
		part := parts[i]
		if literal == "*" {
			return prefix || part != ""
		}
		if prefix && i == len(parts)-1 {
			return literal == "" || strings.HasPrefix(literal, part)
		}
		if part == "" || literal != "" && literal != part {
			return false
		}
	}
	return len(parts) == len(pattern)
}

func (s *Store) backend(key string) storage.Store {
	if IsPayload(key) {
		return s.payload
	}
	return s.state
}

func (s *Store) Get(ctx context.Context, key string) (storage.Object, error) {
	return s.backend(key).Get(ctx, key)
}

func (s *Store) Head(ctx context.Context, key string) (storage.Entry, error) {
	return s.backend(key).Head(ctx, key)
}

func (s *Store) Put(ctx context.Context, key string, body io.Reader, size int64, options storage.PutOptions) (storage.Entry, error) {
	return s.backend(key).Put(ctx, key, body, size, options)
}

func (s *Store) Delete(ctx context.Context, key string) error {
	return s.backend(key).Delete(ctx, key)
}

func (s *Store) DeleteIfMatch(ctx context.Context, key, version string) error {
	return s.backend(key).DeleteIfMatch(ctx, key, version)
}

func (s *Store) GetIfMatch(ctx context.Context, key, version string) (storage.Object, error) {
	if version == "" {
		return s.Get(ctx, key)
	}
	object, err := storage.GetIfMatch(ctx, s.backend(key), key, version)
	if err == nil && object.Version != version {
		_ = object.Body.Close()
		return storage.Object{}, storage.ErrConditionFailed
	}
	return object, err
}

func (s *Store) Fingerprint(ctx context.Context, key string) (storage.Entry, string, error) {
	if backend, ok := s.backend(key).(storage.Fingerprinter); ok {
		return backend.Fingerprint(ctx, key)
	}
	return storage.Entry{}, "", nil
}

func (s *Store) OpenPayload(ctx context.Context, key string) (storage.Payload, error) {
	if backend, ok := s.backend(key).(storage.PayloadOpener); ok {
		return backend.OpenPayload(ctx, key)
	}
	return storage.Payload{}, errors.ErrUnsupported
}

func (s *Store) PutVerified(ctx context.Context, key string, body io.Reader, size int64, options storage.VerifiedPutOptions) (storage.Entry, error) {
	if backend, ok := s.backend(key).(storage.VerifiedPutter); ok {
		return backend.PutVerified(ctx, key, body, size, options)
	}
	return storage.Entry{}, errors.ErrUnsupported
}

func (s *Store) SetHTTPAttemptObserver(observer storage.HTTPAttemptObserver) {
	if backend, ok := s.payload.(interface {
		SetHTTPAttemptObserver(storage.HTTPAttemptObserver)
	}); ok {
		backend.SetHTTPAttemptObserver(observer)
	}
}

func (s *Store) ReplayUsage() (int64, int64, int) {
	if backend, ok := s.payload.(interface{ ReplayUsage() (int64, int64, int) }); ok {
		return backend.ReplayUsage()
	}
	return 0, 0, 0
}

func (s *Store) CleanupOrphans(ctx context.Context, age time.Duration, limit int) (int, error) {
	if cleaner, ok := s.payload.(interface {
		CleanupOrphans(context.Context, time.Duration, int) (int, error)
	}); ok {
		return cleaner.CleanupOrphans(ctx, age, limit)
	}
	return 0, nil
}

func (s *Store) CleanupOrphansStep(ctx context.Context, age time.Duration, token string) (string, int, error) {
	if backend, ok := s.payload.(interface {
		CleanupOrphansStep(context.Context, time.Duration, string) (string, int, error)
	}); ok {
		return backend.CleanupOrphansStep(ctx, age, token)
	}
	return "", 0, nil
}

func (s *Store) Close() error {
	return errors.Join(s.state.Close(), s.payload.Close())
}
