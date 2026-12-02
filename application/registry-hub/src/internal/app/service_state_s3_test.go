package app

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"registry-hub/internal/config"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/splitstore"
)

func TestDatabaseStateBypassesS3PayloadStorage(t *testing.T) {
	ctx := t.Context()
	modified := time.Now().UTC().Truncate(time.Second)
	const payloadKey = "cache/objects/a/data"
	var calls atomic.Int64
	var unavailable atomic.Bool
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if unavailable.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if request.URL.Query().Get("list-type") == "2" {
			_, _ = io.WriteString(w, "<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>")
			return
		}
		if request.URL.Path == "/fixture/"+payloadKey && request.Method == http.MethodGet {
			w.Header().Set("ETag", `"original"`)
			w.Header().Set("Content-Length", fmt.Sprint(len("payload")))
			w.Header().Set("Last-Modified", modified.Format(http.TimeFormat))
			_, _ = io.WriteString(w, "payload")
			return
		}
		t.Errorf("unexpected object operation: %s %s", request.Method, request.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer fixture.Close()
	cfg := config.Config{
		StorageBackend: "s3",
		State:          config.StateStorage{Backend: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "state.db")},
		S3: config.S3{
			Endpoint: fixture.URL, Bucket: "fixture", Region: "us-east-1", AllowHTTP: true, UsePathStyle: true,
			AccessKeyID: "fixture", SecretAccessKey: "fixture", MaxConnections: 4, Timeout: time.Second,
			ReplayMemoryBytes: 1 << 20, ReplayMaxMemoryBytes: 1 << 20, ReplayMaxDiskBytes: 1 << 20, ReplayDirectory: t.TempDir(),
		},
	}
	database, err := openStateDatabase(ctx, cfg.State)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	payloadStore, err := openObjectStore(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	store := splitstore.New(database, payloadStore)
	defer store.Close()
	before := calls.Load()
	if err := storage.Probe(ctx, store); err != nil {
		t.Fatal(err)
	}
	prefix := "cache/objects/"
	entry, err := store.Put(ctx, prefix+"a/representations/z.json", strings.NewReader("{}"), 2, storage.PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	entries, _, err := store.List(storage.WithStateListing(ctx), prefix, "", 1)
	if err != nil || len(entries) != 1 || entries[0] != entry || calls.Load() != before {
		t.Fatalf("metadata listing used S3 or changed state metadata: %v, %v (%d S3 requests)", entries, err, calls.Load()-before)
	}
	payload, err := storage.GetIfMatch(ctx, store, payloadKey, `"original"`)
	if err != nil {
		t.Fatal(err)
	}
	defer payload.Body.Close()
	data, err := io.ReadAll(payload.Body)
	if err != nil || string(data) != "payload" {
		t.Fatalf("payload = %q, %v", data, err)
	}
	checkPayload := store.CheckPayload
	if err := probeBackendStorage(ctx, ctx, store, checkPayload); err != nil {
		t.Fatal(err)
	}
	unavailable.Store(true)
	if err := probeBackendStorage(ctx, ctx, store, checkPayload); err == nil {
		t.Fatal("storage health probe missed the payload outage")
	}
}
