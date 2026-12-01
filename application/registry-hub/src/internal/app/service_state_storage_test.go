package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/config"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
)

func TestImportedStateStartsServiceWithExistingLeaseAndPayload(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			cfg := config.Config{StorageBackend: "filesystem", FilesystemRoot: t.TempDir()}
			cfg.State = config.StateStorage{
				Backend: backend, Bootstrap: "imported", SQLitePath: filepath.Join(t.TempDir(), "state.db"),
				PostgresDSN: os.Getenv("REGISTRY_HUB_TEST_POSTGRES_SERVICE_DSN"), PostgresMaxConnections: 4,
			}
			if backend == "postgres" && cfg.State.PostgresDSN == "" {
				t.Skip("requires a dedicated PostgreSQL service test database")
			}
			runImportedStateService(t, cfg)
		})
	}
}

func runImportedStateService(t *testing.T, cfg config.Config) {
	ctx := t.Context()
	files, err := filesystem.New(cfg.FilesystemRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	key, err := loadCursorKey(ctx, files)
	if err != nil {
		t.Fatal(err)
	}
	original, err := lease.NewManager(files).Acquire(ctx, "test/migration", "previous-writer", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.NewManager(files).Release(ctx, original); err != nil {
		t.Fatal(err)
	}
	legacyEntry, err := files.Head(ctx, original.Key)
	if err != nil {
		t.Fatal(err)
	}
	payload := "cache/objects/migration/data"
	data, err := files.Put(ctx, payload, strings.NewReader("payload"), 7, storage.PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if opened, err := openServiceStore(ctx, cfg); err == nil {
		opened.Close()
		t.Fatal("unactivated database started")
	}
	fresh := cfg
	fresh.State.Bootstrap = "fresh"
	if opened, err := openServiceStore(ctx, fresh); err == nil {
		opened.Close()
		t.Fatal("empty state accepted over an existing object store")
	}
	imported, err := MigrateState(ctx, cfg)
	if err != nil || imported.Objects != 2 {
		t.Fatalf("migration objects = %d, error = %v", imported.Objects, err)
	}
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer registry.Close()
	cfg.DistributionURL, err = url.Parse(registry.URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Limits.Workers = 1
	cfg.Limits.PendingTasks = 20
	service, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if string(service.cursorKey) != string(key) {
		t.Fatal("startup regenerated the imported signing key")
	}
	importedEntry, err := service.store.Head(ctx, original.Key)
	if err != nil || sourceEntryIdentity(importedEntry) != sourceEntryIdentity(legacyEntry) {
		t.Fatalf("migration changed the source identity used by durable retries: %+v, %v", importedEntry, err)
	}
	newLease, err := service.tasks.Leases().Acquire(ctx, "test/migration", "candidate", time.Minute)
	if err != nil || newLease.FencingToken != original.FencingToken+1 {
		t.Fatalf("continued lease = %+v error = %v", newLease, err)
	}
	entry, err := service.store.Head(ctx, payload)
	if err != nil || entry.Version != data.Version || entry.Size != data.Size {
		t.Fatalf("existing payload = %+v error = %v", entry, err)
	}
	if err := lease.NewManager(files).Validate(ctx, newLease); !errors.Is(err, lease.ErrLost) {
		t.Fatalf("database write changed the original file store: %v", err)
	}
}

func TestEmptySQLiteStateCanRestart(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{
		StorageBackend: "filesystem", FilesystemRoot: t.TempDir(),
		State: config.StateStorage{Backend: "sqlite", Bootstrap: "fresh", SQLitePath: filepath.Join(t.TempDir(), "state.db")},
	}
	for range 2 {
		store, err := openServiceStore(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := loadCursorKey(ctx, store); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
	cfg.State.SQLitePath = filepath.Join(t.TempDir(), "empty.db")
	if store, err := openServiceStore(ctx, cfg); err == nil {
		store.Close()
		t.Fatal("replacement database started over an initialized namespace")
	}
}

func TestFreshStateResumesAfterWritingBindingBeforeActivation(t *testing.T) {
	ctx := t.Context()
	cfg := config.Config{
		StorageBackend: "filesystem", FilesystemRoot: t.TempDir(),
		State: config.StateStorage{Backend: "sqlite", Bootstrap: "fresh", SQLitePath: filepath.Join(t.TempDir(), "state.db")},
	}
	state, err := openStateDatabase(ctx, cfg.State)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	key, err := loadCursorKey(ctx, state)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := openObjectStore(ctx, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer payload.Close()
	digest := sha256.Sum256(key)
	if err := saveStateBinding(ctx, payload, hex.EncodeToString(digest[:])); err != nil {
		t.Fatal(err)
	}
	store, err := openServiceStore(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	got, err := loadCursorKey(ctx, store)
	if err != nil || string(got) != string(key) {
		t.Fatalf("recovered signing key changed, error = %v", err)
	}
}

func TestDatabaseProbeMarksServiceUnreadyWhenStateIsUnavailable(t *testing.T) {
	ctx := t.Context()
	cfg := config.Config{
		StorageBackend: "filesystem", FilesystemRoot: t.TempDir(),
		State: config.StateStorage{Backend: "sqlite", Bootstrap: "fresh", SQLitePath: filepath.Join(t.TempDir(), "state.db")},
	}
	store, err := openServiceStore(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	gate, err := newWriteGate(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{gate: gate}
	service.storageHealthy.Store(true)
	service.registryHealthy.Store(true)
	service.refreshReadiness()
	if !service.ready.Load() {
		t.Fatal("service with an open gate and healthy dependencies must be ready")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	service.runHealthProbe(probeCtx, func(ctx context.Context) error {
		err := storage.Probe(ctx, store)
		cancel()
		return err
	}, &service.storageHealthy, &service.storageProbeAt, &service.storageProbeSuccess)
	response := httptest.NewRecorder()
	service.AdminHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("readiness with an unavailable state database = %d", response.Code)
	}
}
