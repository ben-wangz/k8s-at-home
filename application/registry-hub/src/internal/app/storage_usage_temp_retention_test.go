package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"registry-hub/internal/auth"
	"registry-hub/internal/config"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"strings"
	"testing"
	"time"
)

func TestStorageUsagePendingPayloadDeletedOnlyAfterCheckpointCommit(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	manager := f.service.tasks.Leases()
	owner, err := manager.Acquire(ctx, "diagnostics/storage-inventory", "pending-payload-cleanup", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Release(ctx, owner)
	state := newStorageCollection()
	state.Snapshot.SnapshotID = inventory.ID("storage", "pending-payload-cleanup")
	key := fmt.Sprintf("%ssnapshots/%s/usage/pending/%s.json", storageInventoryPrefix, state.Snapshot.SnapshotID, inventory.ID("batch", "committed"))
	entry, err := f.service.store.Put(ctx, key, strings.NewReader("[]"), 2, storage.PutOptions{IfAbsent: true})
	if err != nil {
		t.Fatal(err)
	}
	state.UsagePending = &storageUsagePending{Version: 1, SnapshotID: state.Snapshot.SnapshotID, PayloadKey: key}
	if err := f.service.checkpointStorageCollection(ctx, owner, &state); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.store.Head(ctx, key); err != nil {
		t.Fatalf("uncommitted payload was deleted: %v", err)
	}
	previous, _, err := inventory.Read[storageCollection](ctx, f.service.store, storageInventoryPrefix+"checkpoint.json")
	if err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(previous)
	if err != nil {
		t.Fatal(err)
	}
	committed := previous
	committed.UsagePending = nil
	if err := f.service.checkpointStorageCollectionTransition(ctx, owner, &committed, before); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.store.Head(ctx, entry.Key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("committed payload remains: %v", err)
	}
}

func TestStorageUsageRetentionKeepsFinalPagesAndDeletesFinalManifest(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	enableInventory(f)
	ctx := context.Background()
	report := storageSnapshot{
		SnapshotID: inventory.ID("storage", "usage-temp-retention"), CompletedAt: time.Now().UTC(), ExpiresAt: time.Now().Add(time.Hour),
		UsageVersion: 1, UsageRun: storageUsageRun{Stage: "sort", Level: 2, Index: 3}, UsagePages: 1,
	}
	prefix := storageInventoryPrefix + "snapshots/" + report.SnapshotID + "/"
	finalPage := usageRunPage(report.SnapshotID, report.UsageRun, 0)
	finalManifest := usageRunPrefix(report.SnapshotID, report.UsageRun) + "manifest.json"
	intermediatePage := usageRunPage(report.SnapshotID, storageUsageRun{Stage: "reduce", Index: 0}, 0)
	for _, key := range []string{finalPage, finalManifest, intermediatePage} {
		if err := f.service.inventory.Immutable(ctx, key, []storageUsage{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.service.inventory.Immutable(ctx, prefix+"manifest.json", report); err != nil {
		t.Fatal(err)
	}
	if err := inventory.Update(ctx, f.service.store, storageInventoryPrefix+"current.json", func(value *storageSnapshot) error { *value = report; return nil }); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{finalPage, finalManifest, intermediatePage} {
		entry, err := f.service.store.Head(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.service.cleanupStorageObservation(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.service.store.Head(ctx, finalPage); err != nil {
		t.Fatalf("final usage data page was deleted: %v", err)
	}
	for _, key := range []string{finalManifest, intermediatePage} {
		if _, err := f.service.store.Head(ctx, key); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("temporary usage object %s remains: %v", key, err)
		}
	}
}

func TestStorageUsageCompletionCheckpointStartsTemporaryCleanup(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	enableInventory(f)
	f.service.cfg.AdminAuth = config.Auth{Basic: []config.Credential{{Username: "observer", Password: "secret", Permissions: []string{auth.Observe}}}}
	ctx := context.Background()
	manager := f.service.tasks.Leases()
	owner, err := manager.Acquire(ctx, "diagnostics/storage-inventory", "publishing", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	state := newStorageCollection()
	state.UsageMerge.Phase = "done"
	state.Snapshot.CompletedAt = time.Now().UTC()
	state.Snapshot.ExpiresAt = state.Snapshot.CompletedAt.Add(storageInventoryPreviousRetention)
	state.Snapshot.UsageRun = storageUsageRun{Stage: "sort", Level: 2}
	state.Snapshot.UsagePages = 2
	id := state.Snapshot.SnapshotID
	for page := range state.Snapshot.UsagePages {
		key := usageRunPage(id, state.Snapshot.UsageRun, page)
		if err := f.service.inventory.Immutable(ctx, key, []storageUsage{{Domain: "state", ObjectBytes: int64(2 - page)}}); err != nil {
			t.Fatal(err)
		}
	}
	finalManifest := usageRunPrefix(id, state.Snapshot.UsageRun) + "manifest.json"
	reducePage := usageRunPage(id, storageUsageRun{Stage: "reduce"}, 0)
	for _, key := range []string{finalManifest, reducePage} {
		if err := f.service.inventory.Immutable(ctx, key, []storageUsage{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.service.checkpointStorageCollection(ctx, owner, &state); err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.publishStorageCollection(ctx, &state); err != nil {
		t.Fatal(err)
	}
	if err := manager.Release(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := f.service.checkpointStorageCollectionTransition(ctx, owner, &state, before); !errors.Is(err, lease.ErrLost) {
		t.Fatalf("uncommitted publication checkpoint = %v", err)
	}
	for _, key := range []string{reducePage, finalManifest} {
		entry, err := f.service.store.Head(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.service.cleanupStorageObservation(ctx, entry); err != nil {
			t.Fatal(err)
		}
		if _, err := f.service.store.Head(ctx, key); err != nil {
			t.Fatalf("pre-checkpoint cleanup deleted %s: %v", key, err)
		}
	}
	owner, err = manager.Acquire(ctx, "diagnostics/storage-inventory", "takeover", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Release(ctx, owner)
	state, _, err = inventory.Read[storageCollection](ctx, f.service.store, storageInventoryPrefix+"checkpoint.json")
	if err != nil || state.Snapshot.SnapshotID != id {
		t.Fatalf("takeover checkpoint snapshot = %q, %v", state.Snapshot.SnapshotID, err)
	}
	if err := f.service.publishStorageCollection(ctx, &state); err != nil {
		t.Fatal(err)
	}
	fault := &storageReplayFault{Store: f.service.store, target: storageInventoryPrefix + "checkpoint.json", unknown: true}
	f.service.store = fault
	if err := f.service.checkpointStorageCollectionTransition(ctx, owner, &state, before); err != nil || !fault.fired {
		t.Fatalf("unknown checkpoint did not recover: fired=%t, %v", fault.fired, err)
	}
	for _, key := range []string{reducePage, finalManifest} {
		if _, err := f.service.store.Head(ctx, key); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("first cleanup page did not reclaim %s: %v", key, err)
		}
	}
	base := "/api/v1/storage/usage?snapshotID=" + id
	path := base
	for page := range 2 {
		response := diagnosticGet(t, f.service, path)
		var result storageUsagePage
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.SnapshotID != id ||
			len(result.Items) != 1 || result.Items[0].ObjectBytes != int64(2-page) || (result.NextToken != "") != (page == 0) {
			t.Fatalf("usage page %d after cleanup = %d %s", page, response.Code, response.Body)
		}
		path = base + "&token=" + url.QueryEscape(result.NextToken)
	}
}

func TestStorageUsagePendingCleanupProtectsUnreferencedPayloadUntilBuildEnds(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	state := newStorageCollection()
	state.Snapshot.SnapshotID = inventory.ID("storage", "active-pending")
	key := fmt.Sprintf("%ssnapshots/%s/usage/pending/%s.json", storageInventoryPrefix, state.Snapshot.SnapshotID, inventory.ID("batch", "inflight"))
	if err := inventory.Update(ctx, f.service.store, storageInventoryPrefix+"checkpoint.json", func(value *storageCollection) error { *value = state; return nil }); err != nil {
		t.Fatal(err)
	}
	entry, err := f.service.store.Put(ctx, key, strings.NewReader("[]"), 2, storage.PutOptions{IfAbsent: true})
	if err != nil {
		t.Fatal(err)
	}
	entry.ModTime = time.Now().Add(-25 * time.Hour).UnixNano()
	if err := f.service.cleanupStorageObservation(ctx, entry); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.store.Head(ctx, key); err != nil {
		t.Fatalf("active build payload was deleted before its reference could commit: %v", err)
	}
	if err := inventory.Update(ctx, f.service.store, storageInventoryPrefix+"checkpoint.json", func(value *storageCollection) error { *value = storageCollection{}; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := f.service.cleanupStorageObservation(ctx, entry); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.store.Head(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("aged unreferenced payload remains: %v", err)
	}
}
