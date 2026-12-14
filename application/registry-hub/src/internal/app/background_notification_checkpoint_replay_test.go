package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"testing/synctest"
	"time"

	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
)

func testRepairCancelAndTakeover(t *testing.T, s *Service, q workqueue.Queue, holder lease.Lease) {
	job := enqueueRepairTestJob(t, q, "missing")
	removeRepairTestIndex(t, q, job.ID)
	blocked := make(chan struct{}, 1)
	wrapped := &repairBudgetTestStore{Store: s.store, read: func(ctx context.Context, _ string) error {
		blocked <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}}
	s.store = wrapped
	stop := startNotificationTestLeader(t, s, holder, func(_ context.Context, _ *workqueue.Job) (any, bool, error) { return nil, true, nil })
	defer stop()
	select {
	case <-blocked:
	case <-time.After(time.Second):
		t.Fatal("empty index did not trigger repair")
	}
	stop()
	if histogramSamples(t, s.metrics.backgroundProgress.repairDuration, "aborted") != 1 || repairBudgetEvents(t, s, "slice_aborted") != 1 {
		t.Fatal("leader exit was not observed as aborted")
	}
	assertNotifyPermitsReleased(t, s)
	manager := lease.NewManager(s.store)
	if err := manager.Release(t.Context(), holder); err != nil {
		t.Fatal(err)
	}
	newHolder, err := manager.Acquire(t.Context(), "notify-test", "replacement", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	wrapped.read = nil
	stale := startNotificationTestLeader(t, s, holder, func(_ context.Context, _ *workqueue.Job) (any, bool, error) { return nil, true, nil })
	time.Sleep(time.Second)
	stale()
	if count := repairBudgetEvents(t, s, "index_recovered"); count != 0 {
		t.Fatalf("stale holder recovered %g index entries", count)
	}
	processed := make(chan struct{}, 1)
	fresh := startNotificationTestLeader(t, s, newHolder, func(_ context.Context, _ *workqueue.Job) (any, bool, error) {
		processed <- struct{}{}
		return nil, true, nil
	})
	defer fresh()
	select {
	case <-processed:
	case <-time.After(6 * time.Second):
		t.Fatal("replacement owner did not recover missed index")
	}
	synctest.Wait()
	fresh()
	saved, err := q.Read(t.Context(), "notify", job.ID)
	if err != nil || saved.State != "done" || saved.Fence != 1 {
		t.Fatalf("recovered job was not completed once: %+v %v", saved, err)
	}
	assertNotifyPermitsReleased(t, s)
}

func testRepairResumesFailedCheckpoint(t *testing.T, s *Service, q workqueue.Queue, holder lease.Lease) {
	var ids []string
	for i := range 20 {
		ids = append(ids, enqueueRepairTestJob(t, q, fmt.Sprint(i)).ID)
	}
	sort.Strings(ids)
	removeRepairTestIndex(t, q, ids[19])
	firstKey := workqueue.Key("notify", ids[0])
	wrapped := &repairBudgetTestStore{Store: s.store, read: func(_ context.Context, key string) error {
		if key == firstKey {
			return storage.ErrUnavailable
		}
		return nil
	}}
	s.store, q.Store = wrapped, wrapped
	ctx := t.Context()
	status, cursor := workqueue.NewStatus(time.Now()), inventory.Cursor{}
	var budget notificationRepairBudget
	if err := budget.run(ctx, ctx, s, q, &cursor, &status); !errors.Is(err, storage.ErrUnavailable) || cursor.Entities != 16 || status.ErrorEntity != ids[0] {
		t.Fatalf("first slice did not retain position and error: entries=%d error_entity=%q err=%v", cursor.Entities, status.ErrorEntity, err)
	}
	s.queueCheckpoints = &queueCheckpointBuffer{pending: make(map[string]*pendingQueueCheckpoint)}
	s.stageQueueSweep("notify", holder, queueSweepCheckpoint{Cursor: cursor, Status: status, ScanFailed: true, RepairFailed: &budget.round.failed})
	if err := s.flushQueueCheckpoints(ctx); err != nil {
		t.Fatal(err)
	}
	manager := lease.NewManager(s.store)
	if err := manager.Release(ctx, holder); err != nil {
		t.Fatal(err)
	}
	replacement, err := manager.Acquire(ctx, "notify-test", "replacement", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	firstRead := make(chan string, 1)
	wrapped.read = func(_ context.Context, key string) error {
		select {
		case firstRead <- key:
		default:
		}
		return nil
	}
	stop := startNotificationTestLeader(t, s, replacement, func(ctx context.Context, _ *workqueue.Job) (any, bool, error) {
		<-ctx.Done()
		return nil, false, ctx.Err()
	})
	defer stop()
	select {
	case key := <-firstRead:
		if want := workqueue.Key("notify", ids[16]); key != want {
			t.Fatalf("takeover read %s, want saved cursor at %s", key, want)
		}
	case <-time.After(time.Second):
		t.Fatal("takeover did not resume the saved traversal before handling new work")
	}
	synctest.Wait()
	if got := repairBudgetEvents(t, s, "index_recovered"); got != 1 || histogramSamples(t, s.metrics.backgroundProgress.repairDuration, "failed") != 1 || histogramSamples(t, s.metrics.backgroundProgress.repairDuration, "complete") != 0 {
		t.Fatalf("resumed slice recovered %g indexes or reported a failed round as complete", got)
	}
	if err := s.flushQueueCheckpoints(ctx); err != nil {
		t.Fatal(err)
	}
	batch, _, err := inventory.Read[map[string]queueCheckpointEntry](ctx, s.store, queueBatchKey)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := s.readQueueSummary(ctx, "notify", batch)
	if err != nil || summary.Complete || summary.ErrorEntity != ids[0] {
		t.Fatalf("queue summary did not retain the error: %+v %v", summary, err)
	}
	stop()
	assertNotifyPermitsReleased(t, s)
}

func testRepairReplayPartialCommit(t *testing.T, s *Service, q workqueue.Queue, holder lease.Lease) {
	job := enqueueRepairTestJob(t, q, "missing")
	removeRepairTestIndex(t, q, job.ID)
	ctx := t.Context()
	status, cursor := workqueue.NewStatus(time.Now()), inventory.Cursor{}
	wrapped := &repairBudgetTestStore{Store: s.store, unknownIndexCommit: true}
	s.store, q.Store = wrapped, wrapped
	// Stage an older cursor and lose the unflushed update after the index commits.
	s.queueCheckpoints = &queueCheckpointBuffer{pending: make(map[string]*pendingQueueCheckpoint)}
	s.stageQueueSweep("notify", holder, queueSweepCheckpoint{Cursor: cursor, Status: status})
	if err := s.flushQueueCheckpoints(ctx); err != nil {
		t.Fatal(err)
	}
	var first notificationRepairBudget
	if err := first.run(ctx, ctx, s, q, &cursor, &status); !errors.Is(err, storage.ErrUnknownCommit) || !cursor.Done {
		t.Fatalf("unknown commit not recorded: cursor=%+v err=%v", cursor, err)
	}
	persisted, err := s.readQueueSweep(ctx, "notify")
	if err != nil || persisted.Cursor.Done || persisted.Cursor.Entities != 0 {
		t.Fatalf("checkpoint lost its earlier cursor: %+v err=%v", persisted, err)
	}
	var replay notificationRepairBudget
	if err := replay.run(ctx, ctx, s, q, &persisted.Cursor, &persisted.Status); err != nil || !persisted.Cursor.Done {
		t.Fatalf("repair replay did not converge: %+v %v", persisted.Cursor, err)
	}
	entries, err := storage.ScanAfter(ctx, q.Store, notificationIndexPrefixForTest, "", 10)
	if err != nil || len(entries) != 1 || repairBudgetEvents(t, s, "index_recovered") != 0 {
		t.Fatalf("unknown commit replay was counted or duplicated: indexes=%v err=%v", entries, err)
	}
}
