package tasks

import (
	"context"
	"errors"
	"testing"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
)

func TestEmptyDispatchRepairDoesNotWrite(t *testing.T) {
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	manager, err := NewManager(store, 1, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	ctx := context.Background()
	for range 3 {
		if err := manager.repairDispatchIndex(ctx, 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{dispatchRepairKey, "leases/dispatch-index-repair"} {
		if _, err := store.Head(ctx, key); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("empty repair wrote %s: %v", key, err)
		}
	}
}
