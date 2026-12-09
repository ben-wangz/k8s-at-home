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

func TestDatabaseStateStartsServiceWithExistingLeaseAndPayload(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			cfg := config.Config{StorageBackend: "filesystem", FilesystemRoot: t.TempDir()}
			cfg.State = config.StateStorage{
				Backend: backend, SQLitePath: filepath.Join(t.TempDir(), "state.db"),
				PostgresDSN: os.Getenv("REGISTRY_HUB_TEST_POSTGRES_SERVICE_DSN"), PostgresMaxConnections: 4,
			}
			if backend == "postgres" && cfg.State.PostgresDSN == "" {
				t.Skip("requires a dedicated PostgreSQL service test database")
			}
			runDatabaseStateService(t, cfg)
		})
	}
}

func runDatabaseStateService(t *testing.T, cfg config.Config) {
	ctx := t.Context()
	initial, err := openServiceStore(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer initial.Close()
	key, err := loadCursorKey(ctx, initial)
	if err != nil {
		t.Fatal(err)
	}
	original, err := lease.NewManager(initial).Acquire(ctx, "test/restart", "previous-writer", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.NewManager(initial).Release(ctx, original); err != nil {
		t.Fatal(err)
	}
	payload := "cache/objects/restart/data"
	data, err := initial.Put(ctx, payload, strings.NewReader("payload"), 7, storage.PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := initial.Close(); err != nil {
		t.Fatal(err)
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
		t.Fatal("restart regenerated the signing key")
	}
	newLease, err := service.tasks.Leases().Acquire(ctx, "test/restart", "candidate", time.Minute)
	if err != nil || newLease.FencingToken != original.FencingToken+1 {
		t.Fatalf("continued lease = %+v error = %v", newLease, err)
	}
	entry, err := service.store.Head(ctx, payload)
	if err != nil || entry.Version != data.Version || entry.Size != data.Size {
		t.Fatalf("existing payload = %+v error = %v", entry, err)
	}
	files, err := filesystem.OpenReadOnly(cfg.FilesystemRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	if _, err := files.Head(ctx, newLease.Key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("lease state was written to the payload store: %v", err)
	}
	requireReconciledMetricsSnapshot(t, service.store)
}

func TestEmptySQLiteStateCanRestart(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{
		StorageBackend: "filesystem", FilesystemRoot: t.TempDir(),
		State: config.StateStorage{Backend: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "state.db")},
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

func TestEphemeralSQLiteCanBeReplacedWithPersistentPayload(t *testing.T) {
	ctx := t.Context()
	cfg := config.Config{
		StorageBackend: "filesystem", FilesystemRoot: t.TempDir(),
		State: config.StateStorage{
			Backend: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "state.db"), EphemeralBackendStorage: true,
		},
	}
	first, err := openServiceStore(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	const payloadKey = "cache/objects/example/data"
	entry, err := first.Put(ctx, payloadKey, strings.NewReader("payload"), 7, storage.PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.State.SQLitePath = filepath.Join(t.TempDir(), "replacement.db")
	second, err := openServiceStore(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if got, err := second.Head(ctx, payloadKey); err != nil || got.Version != entry.Version {
		t.Fatalf("persistent payload after state replacement = %v, %v", got, err)
	}
}

func TestFreshStateResumesAfterWritingBindingBeforeActivation(t *testing.T) {
	ctx := t.Context()
	cfg := config.Config{
		StorageBackend: "filesystem", FilesystemRoot: t.TempDir(),
		State: config.StateStorage{Backend: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "state.db")},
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
	payload, err := openObjectStore(ctx, cfg)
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
		State: config.StateStorage{Backend: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "state.db")},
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
