package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"testing"
	"time"
)

func TestInventoryRetentionReclaimsPublishedBuildInputsAndKeepsQueryData(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	enableInventory(f)
	ctx := context.Background()
	manager := f.service.tasks.Leases()
	leader, err := manager.Acquire(ctx, "inventory/builder", "publication", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	writer := f.service.inventory.NewWriter(time.Now().UTC(), time.Hour, leader.FencingToken)
	gate, err := f.service.inventoryEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	writer.Snapshot.GCEpoch = gate.Epoch
	image := inventory.Image{ID: inventory.ID("reference", "retention-input"), Scope: "reference", Category: "unknown"}
	objects := []inventory.Object{{ID: "layer", ObjectRef: inventory.ObjectRef{Digest: "sha256:layer"}}}
	if err := writer.AddImage(ctx, image, objects, nil); err != nil {
		t.Fatal(err)
	}
	if err := writer.AddCacheObject(ctx, inventory.Object{ID: "cache-input", ObjectRef: inventory.ObjectRef{Digest: "sha256:cache"}}); err != nil {
		t.Fatal(err)
	}
	deferredKey := inventory.Prefix + "snapshots/" + writer.Snapshot.SnapshotID + "/deferred/work.json"
	if err := f.service.inventory.Immutable(ctx, deferredKey, map[string]string{"phase": "resume"}); err != nil {
		t.Fatal(err)
	}
	for step := 0; step < 100; step++ {
		done, err := writer.AssembleStep(ctx, 4)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		if step == 99 {
			t.Fatal("snapshot assembly did not finish")
		}
	}
	writer.Snapshot.ProjectionObservedAt = time.Now().UTC()
	state := inventoryCheckpoint{Fence: leader.FencingToken, Build: &writer.Snapshot, BuildPhase: 5, Scan: inventoryScan{Complete: true}}
	if err := inventory.Update(ctx, f.service.store, inventory.Prefix+"checkpoint.json", func(value *inventoryCheckpoint) error { *value = state; return nil }); err != nil {
		t.Fatal(err)
	}
	pointerFault := &inventoryPublicationFault{Store: f.service.store, fail: true}
	checkpointFault := &inventoryBackfillStore{Store: pointerFault}
	f.service.store, f.service.inventory.Store = checkpointFault, checkpointFault
	prefix := inventory.Prefix + "snapshots/" + writer.Snapshot.SnapshotID + "/"
	if err := f.service.advanceInventory(ctx, leader, &state); !errors.Is(err, storage.ErrTimeout) {
		t.Fatalf("publication pointer failure = %v", err)
	}
	if _, err := f.service.store.Head(ctx, prefix+"manifest.json"); err != nil {
		t.Fatalf("root manifest was not committed before pointer failure: %v", err)
	}
	checkpointFault.failCheckpoint = true
	if err := f.service.advanceInventory(ctx, leader, &state); !errors.Is(err, storage.ErrTimeout) {
		t.Fatalf("completion checkpoint failure = %v", err)
	}
	if current, _, err := inventory.Read[inventory.Snapshot](ctx, f.service.store, inventory.Prefix+"current.json"); err != nil || current.SnapshotID != writer.Snapshot.SnapshotID {
		t.Fatalf("publication pointer before completion checkpoint = %s, %v", current.SnapshotID, err)
	}
	for step := 0; step < 200; step++ {
		done, err := f.service.cleanupInventorySnapshots(ctx, writer.Snapshot.SnapshotID, "")
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		if step == 199 {
			t.Fatal("inventory retention scan did not finish")
		}
	}
	if _, err := f.service.store.Head(ctx, prefix+"assembly.json"); err != nil {
		t.Fatalf("uncommitted build input was deleted: %v", err)
	}
	if err := manager.Release(ctx, leader); err != nil {
		t.Fatal(err)
	}
	leader, err = manager.Acquire(ctx, "inventory/builder", "takeover", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Release(ctx, leader)
	if err := f.service.claimInventory(ctx, leader, &state); err != nil {
		t.Fatal(err)
	}
	if err := f.service.advanceInventory(ctx, leader, &state); err != nil || state.Build != nil {
		t.Fatalf("takeover did not commit publication: %v", err)
	}
	for _, suffix := range []string{"assembly.json", "captures/" + image.ID + ".json", "cache-entries/cache-input.json", "deferred/work.json"} {
		if _, err := f.service.store.Head(ctx, prefix+suffix); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("temporary object %s remains: %v", suffix, err)
		}
	}
	for _, suffix := range []string{"manifest.json", "entries/" + image.ID + ".json", "members/" + image.ID + ".json", "objects/" + image.ID + "/00000000.json"} {
		if _, err := f.service.store.Head(ctx, inventory.Prefix+"snapshots/"+writer.Snapshot.SnapshotID+"/"+suffix); err != nil {
			t.Fatalf("published object %s was removed: %v", suffix, err)
		}
	}
	images, err := f.service.inventory.Images(ctx, inventory.Query{Kind: "images", Scope: "reference", Limit: 10, Filters: url.Values{}}, nil, time.Minute)
	if err != nil || len(images.Items) != 1 || images.Items[0].ID != image.ID {
		t.Fatalf("image page after retention = %+v, error = %v", images.Items, err)
	}
	page, err := f.service.inventory.Objects(ctx, inventory.Query{Kind: "objects", ImageID: image.ID, Limit: 10, Filters: url.Values{}}, nil, time.Minute)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != "layer" {
		t.Fatalf("object page after retention = %+v, error = %v", page.Items, err)
	}
}

func TestInventoryRetentionKeepsPlaceholderBuildInputsWhileCurrent(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	enableInventory(f)
	ctx := context.Background()
	writer := f.service.inventory.NewWriter(time.Now().UTC(), time.Hour, 1)
	image := inventory.Image{ID: inventory.ID("reference", "placeholder"), Scope: "reference"}
	if err := writer.AddImage(ctx, image, nil, nil); err != nil {
		t.Fatal(err)
	}
	for step := 0; step < 100; step++ {
		done, err := writer.AssembleStep(ctx, 4)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		if step == 99 {
			t.Fatal("snapshot assembly did not finish")
		}
	}
	if err := writer.Publish(ctx, false, []string{"index_backfilling"}); err != nil {
		t.Fatal(err)
	}
	for step := 0; step < 200; step++ {
		done, err := f.service.cleanupInventorySnapshots(ctx, writer.Snapshot.SnapshotID, "")
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		if step == 199 {
			t.Fatal("inventory retention scan did not finish")
		}
	}
	for _, suffix := range []string{"assembly.json", fmt.Sprintf("captures/%s.json", image.ID)} {
		if _, err := f.service.store.Head(ctx, inventory.Prefix+"snapshots/"+writer.Snapshot.SnapshotID+"/"+suffix); err != nil {
			t.Fatalf("placeholder input %s was removed: %v", suffix, err)
		}
	}
}
