package filesystem

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"registry-hub/internal/storage"

	"golang.org/x/sys/unix"
)

type recordCapacityCount struct {
	Count int  `json:"count"`
	Dirty bool `json:"dirty"`
}

func (s *Store) putWithCapacity(ctx context.Context, key string, body io.Reader, size int64, options storage.PutOptions) (storage.Entry, error) {
	if s.readOnly {
		return storage.Entry{}, storage.ErrPermissionDenied
	}
	change := *options.Capacity
	if err := change.Validate(key, options); err != nil {
		return storage.Entry{}, err
	}
	lockPath := filepath.Join(s.root, lockDirectory, "capacity-"+change.Name+".lock")
	fd, err := unix.Open(lockPath, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
	if err != nil {
		return storage.Entry{}, mapError(err)
	}
	lock := os.NewFile(uintptr(fd), lockPath)
	defer lock.Close()
	if err := flockContext(ctx, lock, unix.LOCK_EX); err != nil {
		return storage.Entry{}, mapError(err)
	}
	counterKey := "system/record-capacity/" + change.Name + ".json"
	count, err := s.loadCapacityCount(ctx, counterKey, change)
	if err != nil {
		return storage.Entry{}, err
	}
	next, err := change.Apply(count)
	if err != nil {
		if options.IfMatch != "" {
			current, headErr := s.Head(ctx, key)
			if errors.Is(headErr, storage.ErrNotFound) || headErr == nil && current.Version != options.IfMatch {
				return storage.Entry{}, storage.ErrConditionFailed
			}
			if headErr != nil {
				return storage.Entry{}, headErr
			}
		}
		return storage.Entry{}, err
	}
	// A crash or ambiguous write leaves a dirty count. Rebuild before the next delta.
	if err := s.saveCapacityCount(ctx, counterKey, recordCapacityCount{Count: count, Dirty: true}); err != nil {
		return storage.Entry{}, err
	}
	entry, err := s.put(ctx, key, body, size, options, "")
	if err != nil {
		if errors.Is(err, storage.ErrAlreadyExists) || errors.Is(err, storage.ErrConditionFailed) {
			_ = s.saveCapacityCount(ctx, counterKey, recordCapacityCount{Count: count})
			return storage.Entry{}, err
		}
		return storage.Entry{}, errors.Join(storage.ErrUnknownCommit, err)
	}
	if err := s.saveCapacityCount(ctx, counterKey, recordCapacityCount{Count: next}); err != nil {
		return storage.Entry{}, errors.Join(storage.ErrUnknownCommit, err)
	}
	return entry, nil
}

func (s *Store) loadCapacityCount(ctx context.Context, key string, change storage.RecordCapacityChange) (int, error) {
	data, err := s.capacityObject(ctx, key, 4096)
	if err == nil {
		var counter recordCapacityCount
		if json.Unmarshal(data, &counter) != nil || counter.Count < 0 {
			return 0, storage.ErrCorruptObject
		}
		if !counter.Dirty {
			return counter.Count, nil
		}
	} else if !errors.Is(err, storage.ErrNotFound) {
		return 0, err
	}
	count, err := s.rebuildCapacityCount(ctx, change)
	if err != nil {
		return 0, err
	}
	return count, s.saveCapacityCount(ctx, key, recordCapacityCount{Count: count})
}

func (s *Store) rebuildCapacityCount(ctx context.Context, change storage.RecordCapacityChange) (int, error) {
	count := 0
	for token := ""; ; {
		entries, next, err := s.List(ctx, change.Prefix, token, 1000)
		if err != nil {
			return 0, err
		}
		for _, entry := range entries {
			body, err := s.capacityObject(ctx, entry.Key, 1<<20)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			member := false
			if err == nil {
				member, err = change.Member(entry.Key, body)
			}
			if err != nil && !errors.Is(err, storage.ErrCorruptObject) {
				return 0, err
			}
			if member || err != nil {
				count++
			}
		}
		if next == "" {
			return count, nil
		}
		token = next
	}
}

func (s *Store) capacityObject(ctx context.Context, key string, limit int64) ([]byte, error) {
	object, err := s.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(object.Body, limit+1))
	if err := errors.Join(err, object.Body.Close()); err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, storage.ErrCorruptObject
	}
	return data, nil
}

func (s *Store) saveCapacityCount(ctx context.Context, key string, count recordCapacityCount) error {
	data, err := json.Marshal(count)
	if err != nil {
		return err
	}
	_, err = s.put(ctx, key, bytes.NewReader(data), int64(len(data)), storage.PutOptions{}, "")
	return err
}
