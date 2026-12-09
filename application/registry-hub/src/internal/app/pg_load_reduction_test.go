package app

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"registry-hub/internal/artifact"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
	"registry-hub/internal/storage/filesystem"
	"registry-hub/internal/storage/splitstore"
	"registry-hub/internal/tasks"
	"registry-hub/internal/workqueue"
)

func requireReconciledMetricsSnapshot(t *testing.T, store storage.Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		snapshot, _, err := inventory.Read[reconciledMetrics](ctx, store, metricsSnapshotKey)
		if err == nil {
			for _, family := range metricFamilies {
				status := snapshot.Statuses[family]
				if !status.Complete || status.Resumability != "aggregate_query" || len(snapshot.Values[family]) == 0 {
					t.Fatalf("aggregate snapshot incomplete for %s: %+v", family, status)
				}
			}
			return
		}
		if !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("read aggregate metrics snapshot: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("service startup did not publish an aggregate metrics snapshot")
		case <-ticker.C:
		}
	}
}

func TestMetricsReconcileReflectsSharedStateChanges(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := dbstate.Open(ctx, "sqlite", filepath.Join(root, "state.db"), 1)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := filesystem.New(root)
	if err != nil {
		t.Fatal(err)
	}
	store := splitstore.New(db, payload)
	t.Cleanup(func() { _ = store.Close() })
	setTask := func(key string, state tasks.State, retries int) {
		t.Helper()
		if err := inventory.Update(ctx, store, "tasks/state/"+key, func(item *tasks.Task) error {
			*item = tasks.Task{Status: state, Kind: tasks.BlobKind, Phase: "solidification", Authority: "docker.io", RetryCount: retries, CancelRequested: retries > 1, CancelPhase: "quiesced"}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	setTask("a.json", tasks.Pending, 1)
	setTask("b.json", tasks.Pending, 2)
	collect := func() taskMetricTotals {
		t.Helper()
		data, _, err := collectMetricFamily(ctx, store, "tasks", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		var result taskMetricTotals
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := collect()
	if first.Counts[tasks.Pending] != 2 || first.Runnable != 2 || first.RetryCounts["blob\x00pending"] != 3 || first.CancelCounts["quiesced"] != 1 {
		t.Fatalf("first snapshot: %+v", first)
	}
	setTask("a.json", tasks.Solidified, 1)
	if err := store.Delete(ctx, "tasks/state/b.json"); err != nil {
		t.Fatal(err)
	}
	second := collect()
	if second.Counts[tasks.Solidified] != 1 || second.Counts[tasks.Pending] != 0 || second.Runnable != 0 {
		t.Fatalf("updated snapshot: %+v", second)
	}
	for key, value := range map[string]map[string]any{
		"system/gc/state.json":                      {"sessionIDs": []string{"kept"}},
		"system/solidification/sessions/kept.json":  {"id": "kept", "state": "protected", "uncertainRemoteResult": true},
		"system/solidification/sessions/other.json": {"id": "other", "state": "anchored"},
		"solidification/blobs/intents/one.json":     {"state": "unknown"},
		"cache/objects/a/representations/app.json":  {"state": "cleanup_pending"},
		"cache/objects/a/complete/app.json":         {},
		"cache/objects/b/representations/app.json":  {"state": "complete"},
	} {
		if err := inventory.Update(ctx, store, key, func(dst *map[string]any) error { *dst = value; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err := inventory.Update(ctx, store, "cache/objects/a/data", func(value *string) error { *value = "123"; return nil }); err != nil {
		t.Fatal(err)
	}
	data, counts, err := collectMetricFamily(ctx, store, "protection", time.Now())
	var protection protectionMetricTotals
	if err != nil || json.Unmarshal(data, &protection) != nil || counts["protected"] != 1 || counts["anchored"] != 0 || protection.Blockers["unknown"] != 1 {
		t.Fatalf("protection counts=%v data=%s err=%v", counts, data, err)
	}
	if _, counts, err := collectMetricFamily(ctx, store, "intents", time.Now()); err != nil || counts["other"] != 1 {
		t.Fatalf("intents counts=%v err=%v", counts, err)
	}
	data, _, err = collectMetricFamily(ctx, store, "cache", time.Now())
	var cache artifact.CacheStats
	if err != nil || json.Unmarshal(data, &cache) != nil || cache.Objects != 1 || cache.Bytes != 5 || cache.CleanupPending != 1 || cache.Staging != 1 {
		t.Fatalf("cache data=%s err=%v", data, err)
	}
}

func TestQueueCheckpointBatchKeepsOtherKindsAndRejectsStaleOwners(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	s := f.service
	s.queueCheckpoints = &queueCheckpointBuffer{pending: map[string]*pendingQueueCheckpoint{}}
	manager := lease.NewManager(s.store)
	acquire := func(kind, owner string) lease.Lease {
		t.Helper()
		value, err := manager.Acquire(ctx, "background/queue/"+kind, owner, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	first, another := acquire("notify", "first"), acquire("inventory", "another")
	state := queueSweepCheckpoint{Status: workqueue.NewStatus(time.Now())}
	s.stageQueueSweep("notify", first, state)
	s.stageQueueSweep("inventory", another, state)
	if err := s.flushQueueCheckpoints(ctx); err != nil {
		t.Fatal(err)
	}
	if err := manager.Release(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := acquire("notify", "second")
	if err := manager.Validate(ctx, first); !errors.Is(err, lease.ErrLost) {
		t.Fatalf("stale lease validation: %v", err)
	}
	s.stageQueueSweep("notify", second, state)
	if err := s.flushQueueCheckpoints(ctx); err != nil {
		t.Fatal(err)
	}
	s.stageQueueSweep("notify", first, state)
	if err := s.flushQueueCheckpoints(ctx); err != nil {
		t.Fatal(err)
	}
	batch, _, err := inventory.Read[map[string]queueCheckpointEntry](ctx, s.store, queueBatchKey)
	if err != nil || len(batch) != 2 || batch["notify"].Resume.Fence != second.FencingToken || batch["inventory"].Resume.Fence != another.FencingToken {
		t.Fatalf("batch=%+v err=%v", batch, err)
	}
}

func TestOrdinaryWorkWakeBatchCoalescesAndCriticalWakeBypasses(t *testing.T) {
	s := &Service{diagnosticSourceWakes: make(chan diagnosticSourceWake, 2)}
	now := time.Now()
	first, second := "background/v1/jobs/notify/a.json", "background/v1/jobs/notify/b.json"
	s.deferDiagnosticWorkWake(first, now)
	s.deferDiagnosticWorkWake(first, now.Add(time.Second))
	s.deferDiagnosticWorkWake(second, now)
	s.queueDiagnosticSourceWake(first, now)
	select {
	case wake := <-s.diagnosticSourceWakes:
		if wake.Key != first {
			t.Fatalf("unexpected urgent wake: %+v", wake)
		}
	default:
		t.Fatal("urgent wake was deferred")
	}
	batch := s.diagnosticWorkWakes.take()
	if len(batch) != 1 || !batch[second].Equal(now) {
		t.Fatalf("unexpected delayed work batch: %v", batch)
	}
}
