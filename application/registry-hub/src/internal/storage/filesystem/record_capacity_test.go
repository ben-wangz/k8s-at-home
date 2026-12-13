package filesystem

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"registry-hub/internal/storage"
)

func TestRecordCapacityRebuildsAfterAmbiguousWriteAndReopen(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	change := storage.RecordCapacityChange{
		Name: "recovery", Prefix: "records/", Limit: 1, Delta: 1,
		Member: func(_ string, data []byte) (bool, error) { return string(data) == "active", nil },
	}
	failure := errors.New("injected directory sync failure after record rename")
	syncDirectory := store.ops.syncDir
	store.ops.syncDir = func(path string) error {
		if path == filepath.Join(root, "records") {
			return failure
		}
		return syncDirectory(path)
	}
	put := func(store *Store, key string) error {
		_, err := store.Put(ctx, key, strings.NewReader("active"), 6, storage.PutOptions{IfAbsent: true, Capacity: &change})
		return err
	}
	if err := put(store, "records/first"); !errors.Is(err, storage.ErrUnknownCommit) || !errors.Is(err, failure) {
		t.Fatalf("uncertain write = %v", err)
	}
	const counterKey = "system/record-capacity/recovery.json"
	var counter recordCapacityCount
	if err := json.Unmarshal(readObject(t, store, counterKey), &counter); err != nil || !counter.Dirty || counter.Count != 0 {
		t.Fatalf("counter after uncertain write = %+v (%v)", counter, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := put(reopened, "records/second"); !errors.Is(err, storage.ErrRecordCapacity) {
		t.Fatalf("capacity after reopening = %v", err)
	}
	if err := json.Unmarshal(readObject(t, reopened, counterKey), &counter); err != nil || counter.Dirty || counter.Count != 1 {
		t.Fatalf("rebuilt counter = %+v (%v)", counter, err)
	}
	if _, err := reopened.Head(ctx, "records/second"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("rejected candidate exists: %v", err)
	}
}
