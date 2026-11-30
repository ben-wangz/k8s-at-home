package app

import (
	"context"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"strings"
)

func (s *Service) cleanupPublishedStorageUsage(ctx context.Context, published storageSnapshot) error {
	prefix := storageInventoryPrefix + "snapshots/" + published.SnapshotID + "/"
	snapshot, _, err := inventory.Read[storageSnapshot](ctx, s.store, prefix+"manifest.json")
	if err != nil {
		return err
	}
	if snapshot.SnapshotID != published.SnapshotID || !snapshot.CompletedAt.Equal(published.CompletedAt) ||
		snapshot.ExpiresAt.IsZero() || snapshot.UsageVersion != published.UsageVersion ||
		snapshot.UsageRun != published.UsageRun || snapshot.UsagePages != published.UsagePages {
		return storage.ErrCorruptObject
	}
	return s.cleanupSnapshotInputPage(ctx, prefix+"usage/", func(key string) bool {
		return disposablePublishedUsageKey(key, prefix, snapshot.UsageRun)
	})
}

func disposablePublishedUsageKey(key, snapshotPrefix string, finalRun storageUsageRun) bool {
	usagePrefix := snapshotPrefix + "usage/"
	if !strings.HasPrefix(key, usagePrefix) {
		return false
	}
	id := strings.TrimSuffix(strings.TrimPrefix(snapshotPrefix, storageInventoryPrefix+"snapshots/"), "/")
	finalPrefix := usageRunPrefix(id, finalRun)
	return !strings.HasPrefix(key, finalPrefix) || strings.HasSuffix(key, "/manifest.json")
}
