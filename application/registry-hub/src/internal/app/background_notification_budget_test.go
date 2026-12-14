package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/scheduler"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
)

const notificationIndexPrefixForTest = workqueue.Prefix + "runnable/notify/"

func TestNotificationRepairBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *Service, workqueue.Queue, lease.Lease)
	}{
		{"lookup_finish_first", testRepairAfterFinish},
		{"continuous_work_and_reservation", testRepairWithBusyHandler},
		{"soft_limit_and_error_backoff", testRepairSoftTime},
		{"cancel_and_takeover", testRepairCancelAndTakeover},
		{"resume_failed_checkpoint", testRepairResumesFailedCheckpoint},
		{"replay_partial_commit", testRepairReplayPartialCommit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				s, q, holder := notificationLeaderFixture(t, dir)
				s.metrics = newMetrics()
				tc.run(t, s, q, holder)
			})
		})
	}
}

func testRepairAfterFinish(t *testing.T, s *Service, q workqueue.Queue, holder lease.Lease) {
	job := enqueueRepairTestJob(t, q, "selected")
	handler := make(chan struct{}, 1)
	finish := make(chan struct{})
	checked := make(chan error, 1)
	s.store = &repairBudgetTestStore{Store: s.store, scan: func(ctx context.Context) error {
		_, err := q.Store.Head(ctx, workqueue.ReceiptKey("notify", job.ID))
		checked <- err
		return nil
	}}
	stop := startNotificationTestLeader(t, s, holder, func(ctx context.Context, _ *workqueue.Job) (any, bool, error) {
		handler <- struct{}{}
		select {
		case <-finish:
			return nil, true, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	})
	defer stop()
	select {
	case err := <-checked:
		t.Fatalf("repair preceded handler (receipt check %v)", err)
	case <-handler:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	synctest.Wait()
	close(finish)
	select {
	case err := <-checked:
		if err != nil {
			t.Fatalf("repair preceded durable finish or used a canceled context: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("repair did not run after finish")
	}
	stop()
	assertNotifyPermitsReleased(t, s)
}

func testRepairWithBusyHandler(t *testing.T, s *Service, q workqueue.Queue, holder lease.Lease) {
	var jobs []workqueue.Job
	for i := range 40 {
		jobs = append(jobs, enqueueRepairTestJob(t, q, fmt.Sprint(i)))
	}
	missing := jobs[0]
	removeRepairTestIndex(t, q, missing.ID)
	var scans []time.Time
	var handled int
	s.store = &repairBudgetTestStore{Store: s.store, scan: func(_ context.Context) error {
		if handled < 2 {
			t.Errorf("reservation ran after %d handlers, want at least two skips", handled)
		}
		scans = append(scans, time.Now())
		return nil
	}}
	stop := startNotificationTestLeader(t, s, holder, func(ctx context.Context, job *workqueue.Job) (any, bool, error) {
		handled++
		if handled <= 2 {
			<-ctx.Done() // Finish persists retry under its own context and exhausts this unit.
			return nil, false, ctx.Err()
		}
		return nil, true, nil
	})
	defer stop()
	time.Sleep(40 * time.Second)
	stop()
	if len(scans) == 0 || handled < len(jobs) || repairBudgetEvents(t, s, "slice_skipped") < 2 || repairBudgetEvents(t, s, "index_recovered") != 1 {
		t.Fatalf("repair, retry or drain stalled: scans=%v handlers=%d skips=%g repairs=%g", scans, handled, repairBudgetEvents(t, s, "slice_skipped"), repairBudgetEvents(t, s, "index_recovered"))
	}
	saved, err := q.Read(t.Context(), "notify", missing.ID)
	if err != nil || saved.State != "done" || saved.Fence == 0 {
		t.Fatalf("missing-index job not durably repaired and processed: %+v %v", saved, err)
	}
	assertNotifyPermitsReleased(t, s)
}

func testRepairSoftTime(t *testing.T, s *Service, q workqueue.Queue, _ lease.Lease) {
	for i := range 20 {
		enqueueRepairTestJob(t, q, fmt.Sprint(i))
	}
	wrapped := &repairBudgetTestStore{Store: s.store, read: func(ctx context.Context, _ string) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(60 * time.Millisecond):
			return nil
		}
	}}
	s.store, q.Store = wrapped, wrapped
	ctx := t.Context()
	status, cursor := workqueue.NewStatus(time.Now()), inventory.Cursor{}
	var budget notificationRepairBudget
	if err := budget.run(ctx, ctx, s, q, &cursor, &status); err != nil || cursor.Entities != 2 {
		t.Fatalf("100ms soft boundary: entries=%d err=%v", cursor.Entities, err)
	}
	if err := budget.run(ctx, ctx, s, q, &cursor, &status); err != nil || cursor.Entities != 2 {
		t.Fatalf("repair ran before 500ms interval: entries=%d err=%v", cursor.Entities, err)
	}
	time.Sleep(time.Second) // Lateness never accumulates a second slice of credit.
	wrapped.read = func(ctx context.Context, _ string) error { <-ctx.Done(); return ctx.Err() }
	budget.skipped = notificationRepairMaxSkips
	if !budget.reserve(time.Now()) {
		t.Fatal("due repair debt did not reserve the turn")
	}
	if err := budget.run(ctx, ctx, s, q, &cursor, &status); !errors.Is(err, context.DeadlineExceeded) || cursor.Entities != 2 || !budget.retryEntry {
		t.Fatalf("ordinary timeout did not retain one retry: entries=%d err=%v", cursor.Entities, err)
	}
	if budget.skipped != notificationRepairMaxSkips || !budget.due.Equal(time.Now().Add(time.Second)) {
		t.Fatal("failed slice cleared debt or bypassed backoff")
	}
	time.Sleep(time.Second)
	if budget.reserve(time.Now()) {
		t.Fatal("failed reservation did not give lookup its next turn")
	}
	if !budget.reserve(time.Now()) {
		t.Fatal("extended retry did not reserve a later turn")
	}
	start := time.Now()
	if err := budget.run(ctx, ctx, s, q, &cursor, &status); !errors.Is(err, context.DeadlineExceeded) || cursor.Entities != 3 || budget.retryEntry || time.Since(start) != notificationRepairRetryTime {
		t.Fatalf("permanently stalled entry pinned the cursor or exceeded its retry budget: entries=%d err=%v", cursor.Entities, err)
	}
	if budget.skipped != notificationRepairMaxSkips || !budget.due.Equal(time.Now().Add(time.Second)) {
		t.Fatal("failed retry cleared debt or bypassed backoff")
	}
	time.Sleep(time.Second)
	if budget.reserve(time.Now()) {
		t.Fatal("failed retry did not give lookup its next turn")
	}
	wrapped.read = nil
	if err := budget.run(ctx, ctx, s, q, &cursor, &status); err != nil || cursor.Entities != 19 || budget.skipped != 0 {
		t.Fatalf("bounded slice did not resume with 16 entries: entries=%d err=%v", cursor.Entities, err)
	}
	time.Sleep(notificationRepairInterval)
	if err := budget.run(ctx, ctx, s, q, &cursor, &status); err != nil || !cursor.Done || histogramSamples(t, s.metrics.backgroundProgress.repairDuration, "failed") != 1 || histogramSamples(t, s.metrics.backgroundProgress.repairDuration, "complete") != 0 {
		t.Fatalf("incomplete/error traversal reported success or did not finish: entries=%d err=%v", cursor.Entities, err)
	}
}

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

func enqueueRepairTestJob(t *testing.T, q workqueue.Queue, source string) workqueue.Job {
	t.Helper()
	job, err := q.Enqueue(t.Context(), "notify", source, "payload", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func removeRepairTestIndex(t *testing.T, q workqueue.Queue, id string) {
	t.Helper()
	entries, err := storage.ScanAfter(t.Context(), q.Store, notificationIndexPrefixForTest, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Key, "/"+id+"/") {
			actual, err := q.Store.Head(t.Context(), entry.Key)
			if err != nil {
				t.Fatal(err)
			}
			if err := q.Store.DeleteIfMatch(t.Context(), entry.Key, actual.Version); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("no index entry for %s", id)
}

func assertNotifyPermitsReleased(t *testing.T, s *Service) {
	t.Helper()
	if status := s.backgroundScheduler.Status(scheduler.Ordinary); status.Running != 0 || status.Pending != 0 || status.Blocked != 0 {
		t.Fatalf("notify scheduler leaked a permit or waiter: %+v", status)
	}
}

func repairBudgetEvents(t *testing.T, s *Service, event string) float64 {
	t.Helper()
	return metricValue(t, s.metrics.backgroundProgress.repairEvents.WithLabelValues(event)).GetCounter().GetValue()
}

type repairBudgetTestStore struct {
	storage.Store
	scan               func(context.Context) error
	read               func(context.Context, string) error
	unknownIndexCommit bool
}

func (s *repairBudgetTestStore) List(ctx context.Context, prefix, token string, limit int) ([]storage.Entry, string, error) {
	if prefix == notificationJobPrefix && s.scan != nil {
		if err := s.scan(ctx); err != nil {
			return nil, "", err
		}
	}
	return s.Store.List(ctx, prefix, token, limit)
}

func (s *repairBudgetTestStore) ListAfter(ctx context.Context, prefix, after string, limit int) ([]storage.Entry, error) {
	return storage.ScanAfter(ctx, s.Store, prefix, after, limit)
}

func (s *repairBudgetTestStore) Get(ctx context.Context, key string) (storage.Object, error) {
	if s.read != nil && strings.HasPrefix(key, notificationJobPrefix) {
		if _, purpose := storageWorkLabels(ctx); purpose == "notify_repair" {
			if err := s.read(ctx, key); err != nil {
				return storage.Object{}, err
			}
		}
	}
	return s.Store.Get(ctx, key)
}

func (s *repairBudgetTestStore) Put(ctx context.Context, key string, body io.Reader, size int64, opts storage.PutOptions) (storage.Entry, error) {
	entry, err := s.Store.Put(ctx, key, body, size, opts)
	if err == nil && s.unknownIndexCommit && strings.HasPrefix(key, notificationIndexPrefixForTest) {
		s.unknownIndexCommit = false
		return storage.Entry{}, storage.ErrUnknownCommit
	}
	return entry, err
}
