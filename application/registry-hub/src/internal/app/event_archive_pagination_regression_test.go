package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/auth"
	"registry-hub/internal/config"
	"registry-hub/internal/diagnostics"
	"registry-hub/internal/storage"
)

func TestEventArchivePaginationStartsWithMoreThan4096Batches(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	f.service.cfg.AdminAuth = config.Auth{Basic: []config.Credential{{Username: "observer", Password: "secret", Permissions: []string{auth.Observe}}}}
	f.service.cfg.Diagnostics.EventCompactionEnabled = true
	now := time.Now().UTC()
	yesterday := now.Add(-24 * time.Hour)
	batch := putAppEventBatch(t, context.Background(), f.service.store, []diagnostics.Event{{ID: "first-page", OccurredAt: yesterday}})
	list := &largeEventBatchListing{Store: f.service.store, keys: []string{diagnostics.EventBatchKey(batch.Date, batch.ID)}}
	for index := range 4096 {
		list.keys = append(list.keys, diagnostics.EventBatchKey(now.Format("20060102"), fmt.Sprintf("%064x", index)))
	}
	f.service.store = list
	response := diagnosticGet(t, f.service, "/api/v1/events?limit=1")
	var page eventPage
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil ||
		len(page.Items) != 1 || page.Items[0].ID != "first-page" || page.NextToken == "" {
		t.Fatalf("event page: status=%d body=%s", response.Code, response.Body)
	}
	if list.calls > 6 || list.listed > 35 {
		t.Fatalf("first page scanned too much metadata: %d list calls, %d listed keys", list.calls, list.listed)
	}
}

type largeEventBatchListing struct {
	storage.Store
	keys   []string
	calls  int
	listed int
}

func (s *largeEventBatchListing) ListMetadata(ctx context.Context, prefix, token string, limit int) ([]storage.Entry, string, error) {
	if !strings.HasPrefix(prefix, diagnostics.BatchPrefix) {
		return storage.Scan(ctx, s.Store, prefix, token, limit)
	}
	s.calls++
	var entries []storage.Entry
	start := sort.SearchStrings(s.keys, max(prefix, token))
	for _, key := range s.keys[start:] {
		if !strings.HasPrefix(key, prefix) {
			break
		}
		if key <= token {
			continue
		}
		if len(entries) == limit {
			return entries, entries[len(entries)-1].Key, nil
		}
		entries = append(entries, storage.Entry{Key: key})
		s.listed++
	}
	return entries, "", nil
}

func (s *largeEventBatchListing) ListAfter(ctx context.Context, prefix, after string, limit int) ([]storage.Entry, error) {
	entries, _, err := s.ListMetadata(ctx, prefix, after, limit)
	return entries, err
}

func TestEventArchivePaginationMergesPhysicalAndArchivedBatchesAcrossDates(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	now := time.Now().UTC()
	yesterday := now.Add(-24 * time.Hour)
	kinds := []struct {
		id string
		at time.Time
	}{
		{"archived", yesterday}, {"physical", yesterday}, {"filtered", yesterday}, {"new-day", now},
	}
	var batches []diagnostics.EventBatch
	for _, kind := range kinds {
		component := "kept"
		if kind.id == "filtered" {
			component = "excluded"
		}
		batches = append(batches, putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{
			{ID: kind.id, Component: component, OccurredAt: kind.at},
		}))
	}
	archived := batches[0]
	entry, err := f.service.store.Head(ctx, diagnostics.EventBatchKey(archived.Date, archived.ID))
	if err != nil {
		t.Fatal(err)
	}
	if count, err := diagnostics.CompactEventBatchPage(ctx, ctx, f.service.store, archived.Date, []storage.Entry{entry},
		diagnostics.EventArchiveDefaultMaxBytes, 7*24*time.Hour, now.Add(2*time.Hour)); err != nil || count != 1 {
		t.Fatalf("compaction = %d, %v", count, err)
	}
	if batches[1].ID < batches[0].ID {
		batches[0], batches[1] = batches[1], batches[0]
	}
	want := []string{batches[0].Events[0].ID, batches[1].Events[0].ID, batches[3].Events[0].ID}
	var got []string
	cursor := diagnosticCursor{Phase: 1, BatchMode: 1}
	for range len(want) {
		var page eventPage
		if err := f.service.appendArchivedDiagnosticBatchPage(ctx, &page, url.Values{"component": {"kept"}}, time.Time{}, time.Time{}, &cursor, 1); err != nil {
			t.Fatal(err)
		}
		for _, event := range page.Items {
			got = append(got, event.ID)
		}
	}
	if !slices.Equal(got, want) || cursor.Phase != 2 {
		t.Fatalf("event order = %v, want %v, cursor = %+v", got, want, cursor)
	}
}

func TestEventArchivePaginationSkipsDatesOutsideQuery(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	f.service.cfg.AdminAuth = config.Auth{Basic: []config.Credential{{Username: "observer", Password: "secret", Permissions: []string{auth.Observe}}}}
	f.service.cfg.Diagnostics.EventCompactionEnabled = true
	today := time.Now().UTC().Truncate(24 * time.Hour)
	yesterday := today.Add(-24 * time.Hour)
	older := putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{ID: "too-early", OccurredAt: yesterday.Add(-time.Hour)}})
	putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{ID: "within-window", OccurredAt: yesterday}})
	later := putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{ID: "too-late", OccurredAt: today}})
	fault := &eventManifestReadFault{Store: f.service.store, keys: map[string]bool{
		diagnostics.EventArchiveManifestKey(older.Date): true,
		diagnostics.EventArchiveManifestKey(later.Date): true,
	}}
	f.service.store = fault
	query := url.Values{"limit": {"1"}, "since": {yesterday.Format(time.RFC3339)}, "before": {today.Format(time.RFC3339)}}
	response := diagnosticGet(t, f.service, "/api/v1/events?"+query.Encode())
	var page eventPage
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil ||
		len(page.Items) != 1 || page.Items[0].ID != "within-window" || page.NextToken != "" || fault.reads != 0 {
		t.Fatalf("bounded event page = %d %s, excluded manifest reads = %d", response.Code, response.Body, fault.reads)
	}
	query.Set("before", today.Add(time.Second).Format(time.RFC3339))
	response = diagnosticGet(t, f.service, "/api/v1/events?"+query.Encode())
	page = eventPage{}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil ||
		len(page.Items) != 1 || page.Items[0].ID != "within-window" || page.NextToken == "" || fault.reads != 1 {
		t.Fatalf("full event page with failed lookahead = %d %s, manifest reads = %d", response.Code, response.Body, fault.reads)
	}
	query.Set("token", page.NextToken)
	if response := diagnosticGet(t, f.service, "/api/v1/events?"+query.Encode()); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("resumed request did not report storage failure: %d %s", response.Code, response.Body)
	}
}

func TestEventArchivePaginationKeepsFullLegacyPageWhenBatchLookaheadFails(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprint("compaction_enabled=", enabled), func(t *testing.T) {
			f := newStagedAcceptanceFixture(t, 1<<20)
			ctx := context.Background()
			f.service.cfg.AdminAuth = config.Auth{Basic: []config.Credential{{Username: "observer", Password: "secret", Permissions: []string{auth.Observe}}}}
			f.service.cfg.Diagnostics.EventCompactionEnabled = enabled
			now := time.Now().UTC()
			at := now.Add(-24 * time.Hour)
			legacy := diagnostics.Event{ID: "legacy", OccurredAt: at}
			if err := putHistoryCleanupJSON(ctx, f.service.store, diagnostics.EventKey(legacy), legacy, storage.PutOptions{IfAbsent: true}); err != nil {
				t.Fatal(err)
			}
			batch := putAppEventBatch(t, ctx, f.service.store, []diagnostics.Event{{ID: "archived", OccurredAt: at}})
			archiveAt := now.Add(2 * time.Hour)
			if count, err := diagnostics.CompactEventBatches(ctx, f.service.store, batch.Date,
				diagnostics.EventArchiveDefaultMaxBytes, 7*24*time.Hour, archiveAt); err != nil || count != 1 {
				t.Fatalf("compaction = %d, %v", count, err)
			}
			source, err := f.service.store.Head(ctx, diagnostics.EventBatchKey(batch.Date, batch.ID))
			if err != nil {
				t.Fatal(err)
			}
			if _, deleted, err := diagnostics.ReclaimArchivedEventBatchEntry(ctx, f.service.store, batch.Date, source, archiveAt.Add(time.Hour)); err != nil || !deleted {
				t.Fatalf("reclaim source = %t, %v", deleted, err)
			}
			fault := &eventManifestReadFault{Store: f.service.store}
			if enabled {
				fault.keys = map[string]bool{diagnostics.EventArchiveManifestKey(batch.Date): true}
			} else {
				fault.failArchiveListing = true
			}
			f.service.store = fault
			const query = "/api/v1/events?limit=1"
			response := diagnosticGet(t, f.service, query)
			var page eventPage
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil ||
				len(page.Items) != 1 || page.Items[0].ID != legacy.ID || page.NextToken == "" || fault.reads != 1 {
				t.Fatalf("legacy page = %d %s, failed lookaheads = %d", response.Code, response.Body, fault.reads)
			}
			resume := query + "&token=" + url.QueryEscape(page.NextToken)
			if response := diagnosticGet(t, f.service, resume); response.Code != http.StatusServiceUnavailable {
				t.Fatalf("continued storage failure = %d %s", response.Code, response.Body)
			}
			fault.keys, fault.failArchiveListing = nil, false
			response = diagnosticGet(t, f.service, resume)
			page = eventPage{}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil ||
				len(page.Items) != 1 || page.Items[0].ID != batch.Events[0].ID || page.NextToken != "" {
				t.Fatalf("recovered archive page = %d %s", response.Code, response.Body)
			}
		})
	}
}

type eventManifestReadFault struct {
	storage.Store
	keys               map[string]bool
	failArchiveListing bool
	reads              int
}

func (s *eventManifestReadFault) Get(ctx context.Context, key string) (storage.Object, error) {
	if s.keys[key] {
		s.reads++
		return storage.Object{}, storage.ErrUnavailable
	}
	return s.Store.Get(ctx, key)
}

func (s *eventManifestReadFault) ListMetadata(ctx context.Context, prefix, token string, limit int) ([]storage.Entry, string, error) {
	if prefix == diagnostics.EventArchivePrefix && s.failArchiveListing {
		s.reads++
		return nil, "", storage.ErrUnavailable
	}
	return storage.Scan(ctx, s.Store, prefix, token, limit)
}
