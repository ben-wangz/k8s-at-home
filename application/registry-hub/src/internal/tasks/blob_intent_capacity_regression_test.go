package tasks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
)

const architectIntentPrefix = "solidification/blobs/intents/"

type architectCapacityStore struct {
	storage.Store
	missing string
	arrived chan struct{}
	proceed chan struct{}
}

func (s *architectCapacityStore) Get(ctx context.Context, key string) (storage.Object, error) {
	if key == s.missing {
		return storage.Object{}, storage.ErrNotFound
	}
	return s.Store.Get(ctx, key)
}

func (s *architectCapacityStore) Put(ctx context.Context, key string, body io.Reader, size int64, opts storage.PutOptions) (storage.Entry, error) {
	if s.arrived != nil && opts.IfAbsent && strings.HasPrefix(key, architectIntentPrefix) {
		select {
		case s.arrived <- struct{}{}:
		case <-ctx.Done():
			return storage.Entry{}, ctx.Err()
		}
		select {
		case <-s.proceed:
		case <-ctx.Done():
			return storage.Entry{}, ctx.Err()
		}
	}
	return s.Store.Put(ctx, key, body, size, opts)
}

func architectIdentity(i int) BlobIdentity {
	return BlobIdentity{Authority: "example.test", Repository: "test/image", Digest: fmt.Sprintf("sha256:%064x", i)}
}

func TestArchitectCapacityContinuesPastVanishedEntry(t *testing.T) {
	ctx := context.Background()
	base, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = base.Close() })
	r := NewRecords(base)
	for i := 1; i <= 2; i++ {
		if _, _, err := r.EnsureBlobIntent(ctx, architectIdentity(i), 1, ""); err != nil {
			t.Fatal(err)
		}
	}
	entries, _, err := base.List(ctx, architectIntentPrefix, "", 10)
	if err != nil || len(entries) != 2 {
		t.Fatalf("fixture list: %v %v", entries, err)
	}
	r = NewRecords(&architectCapacityStore{Store: base, missing: entries[0].Key})
	r.SetMaxBlobIntents(1)
	loaded, _, err := r.ListBlobIntents(ctx, "", 100)
	if err != nil || len(loaded) != 1 || blobIntentKey(loaded[0].ID) != entries[1].Key {
		t.Fatalf("list stopped before the surviving record: %#v %v", loaded, err)
	}
	if _, _, err := r.EnsureBlobIntent(ctx, architectIdentity(3), 1, ""); !errors.Is(err, storage.ErrRecordCapacity) {
		t.Fatalf("want capacity rejection, got %v", err)
	}
}

func TestArchitectCapacityAcrossRecordsInstances(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	base, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = base.Close() })
	shared := &architectCapacityStore{Store: base, arrived: make(chan struct{}, 2), proceed: make(chan struct{})}
	result := make(chan error, 2)
	for i := 1; i <= 2; i++ {
		r := NewRecords(shared)
		r.SetMaxBlobIntents(1)
		go func(i int) {
			_, _, err := r.EnsureBlobIntent(ctx, architectIdentity(i), 1, "")
			result <- err
		}(i)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-shared.arrived:
		case <-ctx.Done():
			t.Fatalf("did not see both admissions reach create: %v", ctx.Err())
		}
	}
	close(shared.proceed)
	a, b := <-result, <-result
	if !(a == nil && errors.Is(b, storage.ErrRecordCapacity) || b == nil && errors.Is(a, storage.ErrRecordCapacity)) {
		t.Fatalf("want one admission and one capacity rejection, got %v and %v", a, b)
	}
}
