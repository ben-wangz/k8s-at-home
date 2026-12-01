package app

import (
	"context"
	"encoding/xml"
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
)

func TestS3StateImportResumesOpaqueCursorAndBypassesS3(t *testing.T) {
	ctx := t.Context()
	modified := time.Now().UTC().Truncate(time.Second)
	objects := []struct{ key, body string }{
		{"cache/objects/a/data", "payload"},
		{"cache/objects/a/representations/z.json", "{}"},
		{"system/referrers/cursor-key", strings.Repeat("s", 32)},
	}
	var calls atomic.Int64
	var unavailable atomic.Bool
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if unavailable.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if request.URL.Query().Get("list-type") == "2" {
			_, _ = io.WriteString(w, "<ListBucketResult><IsTruncated>false</IsTruncated>")
			for _, object := range objects {
				if !strings.HasPrefix(object.key, request.URL.Query().Get("prefix")) ||
					request.URL.Query().Get("continuation-token") == "opaque" && strings.HasSuffix(object.key, "/data") {
					continue
				}
				_, _ = fmt.Fprintf(w, "<Contents><Key>%s</Key><ETag>&#34;original&#34;</ETag><LastModified>%s</LastModified><Size>%d</Size></Contents>",
					xmlEscape(object.key), modified.Format(time.RFC3339), len(object.body))
			}
			_, _ = io.WriteString(w, "</ListBucketResult>")
			return
		}
		for _, object := range objects {
			if request.URL.Path == "/fixture/"+object.key && (request.Method == http.MethodGet || request.Method == http.MethodHead) {
				w.Header().Set("ETag", `"original"`)
				w.Header().Set("Content-Length", fmt.Sprint(len(object.body)))
				w.Header().Set("Last-Modified", modified.Format(http.TimeFormat))
				if request.Method == http.MethodGet {
					_, _ = io.WriteString(w, object.body)
				}
				return
			}
		}
		t.Errorf("unexpected object operation: %s %s", request.Method, request.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer fixture.Close()
	cfg := config.Config{
		StorageBackend: "s3",
		State:          config.StateStorage{Backend: "sqlite", Bootstrap: "imported", SQLitePath: filepath.Join(t.TempDir(), "state.db")},
		S3: config.S3{
			Endpoint: fixture.URL, Bucket: "fixture", Region: "us-east-1", AllowHTTP: true, UsePathStyle: true,
			AccessKeyID: "fixture", SecretAccessKey: "fixture", MaxConnections: 4, Timeout: time.Second,
			ReplayMemoryBytes: 1 << 20, ReplayMaxMemoryBytes: 1 << 20, ReplayMaxDiskBytes: 1 << 20, ReplayDirectory: t.TempDir(),
		},
	}
	result, err := MigrateState(ctx, cfg)
	if err != nil || result.Objects != 2 {
		t.Fatalf("S3 import = %+v, %v", result, err)
	}
	store, err := openServiceStore(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	before := calls.Load()
	if err := storage.Probe(ctx, store); err != nil {
		t.Fatal(err)
	}
	prefix := "cache/objects/"
	entries, _, err := store.List(storage.WithStateListing(ctx), prefix, "", 1)
	if err != nil || len(entries) != 1 || entries[0].Version != `"original"` || entries[0].ModTime != modified.UnixNano() || calls.Load() != before {
		t.Fatalf("metadata listing used S3 or changed state metadata: %v, %v (%d S3 requests)", entries, err, calls.Load()-before)
	}
	entries, _, err = store.List(storage.WithStateListing(ctx), prefix, "opaque", 1)
	if err != nil || len(entries) != 1 || entries[0].Key != objects[1].key {
		t.Fatalf("legacy continuation = %v, %v", entries, err)
	}
	payload, err := storage.GetIfMatch(ctx, store, objects[0].key, `"original"`)
	if err != nil {
		t.Fatal(err)
	}
	defer payload.Body.Close()
	data, err := io.ReadAll(payload.Body)
	if err != nil || string(data) != objects[0].body {
		t.Fatalf("payload = %q, %v", data, err)
	}
	checkPayload := store.(interface{ CheckPayload(context.Context) error }).CheckPayload
	if err := probeBackendStorage(ctx, ctx, store, checkPayload); err != nil {
		t.Fatal(err)
	}
	unavailable.Store(true)
	if err := probeBackendStorage(ctx, ctx, store, checkPayload); err == nil {
		t.Fatal("storage health probe missed the payload outage")
	}
}

func xmlEscape(key string) string {
	var escaped strings.Builder
	_ = xml.EscapeText(&escaped, []byte(key))
	return escaped.String()
}
