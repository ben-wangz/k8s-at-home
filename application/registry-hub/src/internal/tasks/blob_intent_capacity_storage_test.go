package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
	"registry-hub/internal/storage/filesystem"
)

func TestBlobIntentCapacityMigrationAcrossStores(t *testing.T) {
	for _, backend := range []string{"filesystem", "sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			open := func() storage.Store {
				var store storage.Store
				var err error
				switch backend {
				case "filesystem":
					store, err = filesystem.New(dir)
				case "sqlite":
					store, err = dbstate.Open(ctx, backend, filepath.Join(dir, "state.db"), 2)
				case "postgres":
					address := os.Getenv("REGISTRY_HUB_TEST_INTENT_CAPACITY_POSTGRES_DSN")
					if address == "" {
						t.Skip("set REGISTRY_HUB_TEST_INTENT_CAPACITY_POSTGRES_DSN to a fresh isolated database")
					}
					store, err = dbstate.Open(ctx, backend, address, 3)
				}
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				return store
			}
			a, b := open(), open()
			checkBlobIntentCapacityMigration(t, a, b)
		})
	}
}

func checkBlobIntentCapacityMigration(t *testing.T, a, b storage.Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	legacyOne, legacyTwo := strings.Repeat("a", 32), strings.Repeat("b", 32)
	for i, id := range []string{legacyOne, legacyTwo} {
		now := time.Now().UTC()
		data, err := json.Marshal(BlobIntent{SchemaVersion: solidificationRecordSchema, ID: id, Identity: architectIdentity(i + 1), State: IntentWaitingCache, Round: 1, Generation: 1, CreatedAt: now, UpdatedAt: now})
		if err == nil {
			_, err = a.Put(ctx, blobIntentKey(id), bytes.NewReader(data), int64(len(data)), storage.PutOptions{IfAbsent: true})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	// A malformed historical row stays in the count after healthy records release their slots.
	malformed := "{"
	if _, err := a.Put(ctx, blobIntentKey(strings.Repeat("c", 32)), strings.NewReader(malformed), int64(len(malformed)), storage.PutOptions{IfAbsent: true}); err != nil {
		t.Fatal(err)
	}
	r1, r2 := NewRecords(a), NewRecords(b)
	r1.SetMaxBlobIntents(1)
	r2.SetMaxBlobIntents(1)
	ensure := func(r *Records, i int) error {
		_, _, err := r.EnsureBlobIntent(ctx, architectIdentity(i), 1, "")
		return err
	}
	if err := ensure(r1, 3); !errors.Is(err, storage.ErrRecordCapacity) {
		t.Fatalf("legacy over-limit set must reject growth: %v", err)
	}
	if _, err := r1.SetBlobIntentState(ctx, legacyOne, IntentReady, "", ""); err != nil {
		t.Fatalf("legacy active work must be able to progress: %v", err)
	}
	if _, err := r1.SetBlobIntentState(ctx, legacyOne, IntentVerified, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := ensure(r2, 4); !errors.Is(err, storage.ErrRecordCapacity) {
		t.Fatalf("remaining legacy record must occupy the slot: %v", err)
	}
	if _, err := r2.SetBlobIntentState(ctx, legacyTwo, IntentCancelled, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := ensure(r1, 5); !errors.Is(err, storage.ErrRecordCapacity) {
		t.Fatalf("untrusted legacy record must still occupy a slot after healthy releases: %v", err)
	}
	r1.SetMaxBlobIntents(2)
	r2.SetMaxBlobIntents(2)
	start, results := make(chan struct{}), make(chan error, 2)
	for i, r := range []*Records{r1, r2} {
		go func() {
			<-start
			results <- ensure(r, i+10)
		}()
	}
	close(start)
	x, y := <-results, <-results
	if !(x == nil && errors.Is(y, storage.ErrRecordCapacity) || y == nil && errors.Is(x, storage.ErrRecordCapacity)) {
		t.Fatalf("want one admitted and one rejected, got %v and %v", x, y)
	}
	if _, err := r1.SetBlobIntentState(ctx, legacyOne, IntentReady, "", ""); !errors.Is(err, storage.ErrRecordCapacity) {
		t.Fatalf("inactive-to-active also needs its own slot: %v", err)
	}
}
