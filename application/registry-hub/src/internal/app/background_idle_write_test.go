package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
)

func TestEmptySourceRoundsKeepOneDurableCheckpoint(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 64)
	s := f.service
	ctx := context.Background()
	const kind = "source_tasks"
	holder, err := lease.NewManager(s.store).Acquire(ctx, "background/source/"+kind, "test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := sourceSweepCheckpoint{Round: 1, Status: backgroundScanStatus{Owner: holder.Owner, Fence: holder.FencingToken}}
	var lastSave time.Time
	step := func(context.Context, storage.Entry, *sourceSweepCheckpoint) error {
		t.Fatal("empty source yielded an entry")
		return nil
	}
	turn := func() string {
		t.Helper()
		if err := s.runSourceScanTurn(ctx, holder, kind, "test-empty/", &checkpoint, step, nil, &lastSave); err != nil {
			t.Fatal(err)
		}
		status, err := readSourceScanStatus(ctx, s.store, kind)
		if err != nil || !status.Complete || status.Fence != holder.FencingToken {
			t.Fatalf("authoritative scan status: %+v, %v", status, err)
		}
		entry, err := s.store.Head(ctx, sourceSweepKey(kind))
		if err != nil {
			t.Fatal(err)
		}
		return entry.Version
	}
	version := turn()
	if checkpoint.NextRound.Before(lastSave.Add(29 * time.Second)) {
		t.Fatalf("empty scan did not back off: %s", checkpoint.NextRound.Sub(lastSave))
	}
	if current := turn(); current != version {
		t.Fatal("empty round rewrote the checkpoint")
	}
	lastSave = time.Now().Add(-sourceIdleCheckpointInterval)
	if current := turn(); current == version {
		t.Fatal("empty scan did not persist freshness after the interval")
	}
	if _, err := s.store.Head(ctx, "background/v1/scans/"+kind+".json"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("duplicate status write: %v", err)
	}
	if err := inventory.Update(ctx, s.store, "test-empty/new.json", func(value *string) error { *value = "new"; return nil }); err != nil {
		t.Fatal(err)
	}
	step = func(context.Context, storage.Entry, *sourceSweepCheckpoint) error { return nil }
	turn()
	stored, _, err := inventory.Read[sourceSweepCheckpoint](ctx, s.store, sourceSweepKey(kind))
	if err != nil || stored.Status.Counts["processed"] != 1 {
		t.Fatalf("nonempty round did not commit its progress: %+v, %v", stored, err)
	}
}
