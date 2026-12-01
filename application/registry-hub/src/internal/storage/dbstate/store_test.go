package dbstate

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"registry-hub/internal/storage"
)

func TestDatabaseStorageContract(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			address := filepath.Join(t.TempDir(), "state.sqlite")
			if backend == "postgres" {
				address = os.Getenv("REGISTRY_HUB_TEST_POSTGRES_DSN")
				if address == "" {
					t.Skip("requires an isolated PostgreSQL database")
				}
			}
			runStorageContract(t, backend, address)
		})
	}
}

func runStorageContract(t *testing.T, backend, address string) {
	ctx := t.Context()
	store, err := Open(ctx, backend, address, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := storage.Probe(ctx, store); err != nil {
		t.Fatal(err)
	}
	peer, err := Open(ctx, backend, address, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	prefix := "contract/" + t.TempDir() + "/"
	prefix = strings.ReplaceAll(prefix, "//", "/")
	for _, suffix := range []string{"é", "a", "A", "a%_b", "z"} {
		if _, err := store.Put(ctx, prefix+suffix, strings.NewReader(""), 0, storage.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	assertOrder(t, peer, prefix)
	key := prefix + "conditional"
	if got := raceWrites(t, []*Store{store, peer}, key, storage.PutOptions{IfAbsent: true}, storage.ErrAlreadyExists); got != 1 {
		t.Fatalf("conditional create winners = %d", got)
	}
	initial, err := store.Head(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if got := raceWrites(t, []*Store{store, peer}, key, storage.PutOptions{IfMatch: initial.Version}, storage.ErrConditionFailed); got != 1 {
		t.Fatalf("conditional update winners = %d", got)
	}
	if err := peer.DeleteIfMatch(ctx, key, initial.Version); !errors.Is(err, storage.ErrConditionFailed) {
		t.Fatalf("stale conditional deletion = %v", err)
	}
	if _, err := store.Put(ctx, key, strings.NewReader("short"), 8, storage.PutOptions{}); !errors.Is(err, storage.ErrCorruptObject) {
		t.Fatalf("short write = %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.Head(cancelled, key); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled read = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, backend, address, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	object, err := reopened.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(object.Body)
	object.Body.Close()
	if err != nil || string(body) != "x" || object.Version == initial.Version {
		t.Fatalf("reopened conditional write = %s revision %s error %v", body, object.Version, err)
	}
}

func assertOrder(t *testing.T, store *Store, prefix string) {
	t.Helper()
	var keys []string
	var token string
	for {
		page, next, err := store.List(t.Context(), prefix, token, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range page {
			keys = append(keys, strings.TrimPrefix(entry.Key, prefix))
		}
		if next == "" {
			break
		}
		if next == token {
			t.Fatal("listing token did not advance")
		}
		token = next
	}
	if !reflect.DeepEqual(keys, []string{"A", "a", "a%_b", "z", "é"}) {
		t.Fatalf("unexpected key order = %v", keys)
	}
}

func raceWrites(t *testing.T, stores []*Store, key string, options storage.PutOptions, expected error) int32 {
	t.Helper()
	var group sync.WaitGroup
	var successes atomic.Int32
	start := make(chan struct{})
	for _, store := range stores {
		group.Go(func() {
			<-start
			_, err := store.Put(t.Context(), key, strings.NewReader("x"), 1, options)
			if err == nil {
				successes.Add(1)
			} else if !errors.Is(err, expected) {
				t.Errorf("concurrent write: %v", err)
			}
		})
	}
	close(start)
	group.Wait()
	return successes.Load()
}
