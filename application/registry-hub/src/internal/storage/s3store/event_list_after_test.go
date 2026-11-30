package s3store

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"registry-hub/internal/storage"
)

func TestScanAfterUsesS3StartAfterWithStoragePrefix(t *testing.T) {
	const prefix = "diagnostics/v2/event-batches/"
	const key = prefix + "20261128/batch.json"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || q.Get("list-type") != "2" || q.Get("prefix") != "backend/"+prefix ||
			q.Get("start-after") != "backend/"+prefix+"202611270" || q.Get("max-keys") != "1" || q.Has("continuation-token") {
			t.Errorf("unexpected S3 list request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>backend/%s</Key><ETag>"batch-version"</ETag><Size>42</Size></Contents></ListBucketResult>`, key)
	}))
	defer server.Close()
	store := newReplayRetryTestStore(t, server.URL, 64<<20, 5<<20)
	defer store.Close()
	store.prefix = "backend"
	entries, err := storage.ScanAfter(context.Background(), store, prefix, prefix+"202611270", 1)
	if err != nil || len(entries) != 1 || entries[0].Key != key || entries[0].Version != `"batch-version"` {
		t.Fatalf("list after = %+v, %v", entries, err)
	}
}
