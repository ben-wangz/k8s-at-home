package app

import (
	"context"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"strings"
	"time"
)

func (s *Service) cleanupInventorySnapshots(ctx context.Context, current, pendingPlaceholder string) (bool, error) {
	if current == "" {
		snapshot, _, err := inventory.Read[inventory.Snapshot](ctx, s.store, inventory.Prefix+"current.json")
		if err == nil {
			current = snapshot.SnapshotID
		} else if !errors.Is(err, storage.ErrNotFound) {
			return false, err
		}
	}
	token, _, err := inventory.Read[string](ctx, s.store, inventory.Prefix+"retention.json")
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	checkpoint, _, err := inventory.Read[inventoryCheckpoint](ctx, s.store, inventory.Prefix+"checkpoint.json")
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	entries, next, err := storage.Scan(ctx, s.store, inventory.Prefix+"snapshots/", token, 1)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		id, _, ok := strings.Cut(strings.TrimPrefix(entry.Key, inventory.Prefix+"snapshots/"), "/")
		if !ok || id == pendingPlaceholder || checkpoint.Build != nil && id == checkpoint.Build.SnapshotID {
			continue
		}
		prefix := inventory.Prefix + "snapshots/" + id + "/"
		snapshot, _, err := inventory.Read[inventory.Snapshot](ctx, s.store, prefix+"manifest.json")
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return false, err
		}
		expired := err == nil && !snapshot.ExpiresAt.After(time.Now())
		if err == nil {
			if snapshot.SnapshotID != id {
				return false, storage.ErrCorruptObject
			}
		}
		if errors.Is(err, storage.ErrNotFound) && id != current {
			expired = entry.ModTime != 0 && time.Since(time.Unix(0, entry.ModTime)) > s.inventoryConfig().SnapshotRetention
		}
		temporary := err == nil && inventoryTemporaryKey(entry.Key, prefix) && !(id == current && inventoryPlaceholder(snapshot))
		if temporary || expired && id != current {
			if _, _, err := s.deleteHistoryEntryConditional(ctx, entry); err != nil && !errors.Is(err, storage.ErrConditionFailed) {
				return false, err
			}
		}
	}
	err = inventory.Update(ctx, s.store, inventory.Prefix+"retention.json", func(value *string) error { *value = next; return nil })
	return next == "", err
}

func (s *Service) cleanupPublishedInventoryInputs(ctx context.Context, id string) error {
	ctx = withStorageReason(ctx, "inventory_maintenance")
	prefix := inventory.Prefix + "snapshots/" + id + "/"
	snapshot, _, err := inventory.Read[inventory.Snapshot](ctx, s.store, prefix+"manifest.json")
	if err != nil {
		return err
	}
	if snapshot.SnapshotID != id || snapshot.ObservedAt.IsZero() || snapshot.ExpiresAt.IsZero() {
		return storage.ErrCorruptObject
	}
	if inventoryPlaceholder(snapshot) {
		return nil
	}
	return s.cleanupSnapshotInputPage(ctx, prefix, func(key string) bool {
		return inventoryTemporaryKey(key, prefix)
	})
}

func (s *Service) cleanupSnapshotInputPage(ctx context.Context, prefix string, temporary func(string) bool) error {
	entries, _, err := storage.Scan(ctx, s.store, prefix, "", 8)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Key, prefix) && temporary(entry.Key) {
			if _, _, err := s.deleteHistoryEntryConditional(ctx, entry); err != nil {
				return err
			}
		}
	}
	return nil
}

func inventoryTemporaryKey(key, prefix string) bool {
	relative := strings.TrimPrefix(key, prefix)
	return relative == "assembly.json" || strings.HasPrefix(relative, "captures/") ||
		strings.HasPrefix(relative, "cache-entries/") || strings.HasPrefix(relative, "deferred/")
}

func inventoryPlaceholder(snapshot inventory.Snapshot) bool {
	for _, reason := range snapshot.Reasons {
		if reason == "index_backfilling" {
			return true
		}
	}
	return false
}
