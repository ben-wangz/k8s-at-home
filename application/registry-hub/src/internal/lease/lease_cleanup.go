package lease

import (
	"context"
	"errors"
	"time"

	"registry-hub/internal/storage"
)

// DeleteInactive conditionally removes a released or expired held lease.
func (m *Manager) DeleteInactive(ctx context.Context, key string) (bool, error) {
	ctx = context.WithValue(ctx, operationKey{}, "lease_cleanup")
	object, current, err := m.read(ctx, key)
	if errors.Is(err, storage.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	inactive := current.State == "released" ||
		current.State == "held" && !current.ExpiresAt.IsZero() && !current.ExpiresAt.After(time.Now())
	if !inactive {
		return false, nil
	}
	if object.Version == "" {
		return false, storage.ErrUnavailable
	}
	err = m.store.DeleteIfMatch(ctx, key, object.Version)
	if errors.Is(err, storage.ErrNotFound) {
		return true, nil
	}
	if errors.Is(err, storage.ErrConditionFailed) {
		return false, nil
	}
	if errors.Is(err, storage.ErrUnknownCommit) {
		current, headErr := m.store.Head(ctx, key)
		if errors.Is(headErr, storage.ErrNotFound) {
			return true, nil
		}
		if headErr != nil {
			return false, errors.Join(err, headErr)
		}
		if current.Version != object.Version {
			return false, nil
		}
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// DeleteReleased removes a released lease only while it still belongs to the supplied owner and fence.
func (m *Manager) DeleteReleased(ctx context.Context, holder Lease) (bool, error) {
	ctx = context.WithValue(ctx, operationKey{}, "lease_cleanup")
	object, current, err := m.read(ctx, holder.Key)
	if errors.Is(err, storage.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if current.State != "released" || current.Owner != holder.Owner || current.FencingToken != holder.FencingToken {
		return false, nil
	}
	if object.Version == "" {
		return false, storage.ErrUnavailable
	}
	err = m.store.DeleteIfMatch(ctx, holder.Key, object.Version)
	if errors.Is(err, storage.ErrNotFound) {
		return true, nil
	}
	if errors.Is(err, storage.ErrConditionFailed) {
		return false, nil
	}
	if errors.Is(err, storage.ErrUnknownCommit) {
		current, headErr := m.store.Head(ctx, holder.Key)
		if errors.Is(headErr, storage.ErrNotFound) {
			return true, nil
		}
		if headErr != nil {
			return false, errors.Join(err, headErr)
		}
		if current.Version != object.Version {
			return false, nil
		}
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
