package splitstore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
	"registry-hub/internal/storage/filesystem"
)

func TestFilteredMixedPageReturnsProgress(t *testing.T) {
	ctx := t.Context()
	state, err := dbstate.Open(ctx, "sqlite", filepath.Join(t.TempDir(), "state.db"), 1)
	if err != nil {
		t.Fatal(err)
	}
	files, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	payload := &listingStore{Store: files}
	store := New(state, payload)
	defer store.Close()
	for i := range 160 {
		key := fmt.Sprintf("background/v1/retired/%04d.json", i)
		if _, err := files.Put(ctx, key, strings.NewReader("x"), 1, storage.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	const bodyKey = "cache/objects/live/data"
	if _, err := files.Put(ctx, bodyKey, strings.NewReader("x"), 1, storage.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	token := ""
	for page := range 33 {
		entries, next, err := store.ListMetadata(ctx, "", token, 4)
		if err != nil || payload.calls != page+1 {
			t.Fatalf("page %d requested %d payload lists: %v", page, payload.calls, err)
		}
		if page == 32 {
			if len(entries) != 1 || entries[0].Key != bodyKey || next != "" {
				t.Fatalf("last page = %+v, %q", entries, next)
			}
		} else if len(entries) != 0 || next == "" || next == token {
			t.Fatalf("filtered page %d = %+v, %q", page, entries, next)
		}
		token = next
	}
}

type pagedPayloadStore struct {
	storage.Store
	calls int
}

func (s *pagedPayloadStore) ListPageAfter(_ context.Context, _, continuation, after string, limit int) ([]storage.Entry, string, error) {
	s.calls++
	switch {
	case continuation == "" && after == "cache/objects/a/representations/r.json" && limit == 2:
		return nil, "opaque.next+page=", nil
	case continuation == "opaque.next+page=" && after == "cache/objects/a/representations/r.json" && limit == 2:
		return []storage.Entry{{Key: "cache/objects/b/data", Version: "etag"}}, "", nil
	default:
		return nil, "", fmt.Errorf("unexpected payload cursor %q, key %q or limit %d", continuation, after, limit)
	}
}

func TestEmptyPayloadPageCarriesBothCursors(t *testing.T) {
	ctx := t.Context()
	state, err := dbstate.Open(ctx, "sqlite", filepath.Join(t.TempDir(), "state.db"), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	after := "cache/objects/a/representations/r.json"
	if _, err := state.Put(ctx, after, strings.NewReader("x"), 1, storage.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	payload := &pagedPayloadStore{}
	store := New(state, payload)
	entries, token, err := store.ListMetadata(ctx, "", tokenPrefix+after, 1)
	if err != nil || len(entries) != 0 || token == "" || payload.calls != 1 {
		t.Fatalf("empty physical page = %+v, %q, %v, requests %d", entries, token, err, payload.calls)
	}
	entries, next, err := store.ListMetadata(ctx, "", token, 1)
	if err != nil || len(entries) != 1 || entries[0].Key != "cache/objects/b/data" || next != "" || payload.calls != 2 {
		t.Fatalf("resumed page = %+v, %q, %v, requests %d", entries, next, err, payload.calls)
	}
}

type listingStore struct {
	storage.Store
	calls int
}

func (s *listingStore) ListAfter(ctx context.Context, prefix, after string, limit int) ([]storage.Entry, error) {
	s.calls++
	return storage.ScanAfter(ctx, s.Store, prefix, after, limit)
}

func (s *listingStore) List(ctx context.Context, prefix, token string, limit int) ([]storage.Entry, string, error) {
	s.calls++
	return storage.Scan(ctx, s.Store, prefix, strings.TrimPrefix(token, "opaque-"), limit)
}

func TestSplitStoreRoutesMetadataAndMergesPayload(t *testing.T) {
	ctx := t.Context()
	database, err := dbstate.Open(ctx, "sqlite", filepath.Join(t.TempDir(), "state.db"), 1)
	if err != nil {
		t.Fatal(err)
	}
	files, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	objects := &listingStore{Store: files}
	store := New(database, objects)
	defer store.Close()
	prefix := "cache/objects/"
	for _, key := range []string{"a/data", "b/data", "b/staging/part", "c/representations/r.json", "d/data"} {
		if _, err := store.Put(ctx, prefix+key, strings.NewReader("x"), 1, storage.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"a/legacy.json", "b/legacy.json", "b/metadata.json"} {
		if _, err := files.Put(ctx, prefix+key, strings.NewReader("x"), 1, storage.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	assertKeys(t, storage.WithStateListing(ctx), store, prefix, "", []string{"c/representations/r.json"})
	assertKeys(t, ctx, store, prefix+"c/representations/", "", []string{"r.json"})
	if objects.calls != 0 {
		t.Fatalf("metadata listings used payload store %d times", objects.calls)
	}
	assertKeys(t, ctx, store, prefix, "", []string{"a/data", "b/data", "b/staging/part", "c/representations/r.json", "d/data"})
	entries, _, err := store.List(ctx, prefix+"b/data", "", 1)
	if err != nil || len(entries) != 1 || entries[0].Version == "" {
		t.Fatalf("payload listing lost its conditional version: %v, %v", entries, err)
	}
	if err := store.DeleteIfMatch(ctx, entries[0].Key, entries[0].Version); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Head(ctx, prefix+"b/staging/part"); err != storage.ErrNotFound {
		t.Fatalf("payload in state database: %v", err)
	}
	if _, err := files.Head(ctx, prefix+"c/representations/r.json"); err != storage.ErrNotFound {
		t.Fatalf("new state in payload root: %v", err)
	}
}

func TestCleanupOrphansDelegatesToPayload(t *testing.T) {
	ctx := t.Context()
	state, err := dbstate.Open(ctx, "sqlite", filepath.Join(t.TempDir(), "state.db"), 1)
	if err != nil {
		t.Fatal(err)
	}
	payloadRoot := t.TempDir()
	files, err := filesystem.New(payloadRoot)
	if err != nil {
		t.Fatal(err)
	}
	store := New(state, files)
	defer store.Close()
	orphan := filepath.Join(payloadRoot, ".staging-orphan")
	if err := os.WriteFile(orphan, []byte("abandoned"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}

	removed, err := store.CleanupOrphans(ctx, time.Hour, 10)
	if err != nil || removed != 1 {
		t.Fatalf("removed=%d err=%v", removed, err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan file still exists: %v", err)
	}
}

func assertKeys(t *testing.T, ctx context.Context, store *Store, prefix, token string, want []string) {
	t.Helper()
	var got []string
	for range 12 {
		entries, next, err := store.List(ctx, prefix, token, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			got = append(got, strings.TrimPrefix(entry.Key, prefix))
		}
		if next == "" {
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("keys %v, want %v", got, want)
			}
			return
		}
		if token == next {
			t.Fatal("token did not advance")
		}
		token = next
	}
	t.Fatal("listing did not finish")
}
