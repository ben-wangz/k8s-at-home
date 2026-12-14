package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
)

func TestNotificationLookupContinuesWhileRepairRebuildsDueIndexes(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s, q, holder := notificationLeaderFixture(t, dir)
		s.metrics = newMetrics()
		early := make(map[string]bool)
		for i := range 132 {
			job := enqueueRepairTestJob(t, q, fmt.Sprintf("early-%d", i))
			early[workqueue.Key("notify", job.ID)] = i%2 == 0
			if i%2 == 0 {
				if _, err := q.Claim(t.Context(), job); err != nil {
					t.Fatal(err)
				}
			}
		}
		time.Sleep(time.Millisecond)
		healthy := enqueueRepairTestJob(t, q, "healthy-later-page")
		time.Sleep(time.Millisecond)
		missing := make(map[string]bool)
		for i := range 96 {
			missing[enqueueRepairTestJob(t, q, fmt.Sprintf("missing-%d", i)).ID] = true
		}
		entries, err := storage.ScanAfter(t.Context(), q.Store, notificationIndexPrefixForTest, "", 256)
		if err != nil || len(entries) != 229 {
			t.Fatalf("fixture indexes: count=%d err=%v", len(entries), err)
		}
		for _, entry := range entries {
			if missing[strings.Split(strings.TrimPrefix(entry.Key, notificationIndexPrefixForTest), "/")[1]] {
				current, err := q.Store.Head(t.Context(), entry.Key)
				if err != nil {
					t.Fatal(err)
				}
				if err := q.Store.DeleteIfMatch(t.Context(), entry.Key, current.Version); err != nil {
					t.Fatal(err)
				}
			}
		}
		wrapped := &notificationFollowupStore{Store: s.store, early: early}
		s.store = wrapped
		handled := make(chan string, 1)
		stop := startNotificationTestLeader(t, s, holder, func(_ context.Context, job *workqueue.Job) (any, bool, error) {
			select {
			case handled <- job.ID:
			default:
			}
			return nil, true, nil
		})
		defer stop()
		select {
		case id := <-handled:
			if id != healthy.ID {
				t.Fatalf("first handled job %s, want due job on later page %s", id, healthy.ID)
			}
		case <-time.After(6 * time.Second):
			t.Fatalf("lookup never reached the healthy due job while repair recovered %g indexes", repairBudgetEvents(t, s, "index_recovered"))
		}
		synctest.Wait()
		stop()
		if recovered := repairBudgetEvents(t, s, "index_recovered"); recovered < 2 {
			t.Fatalf("repair did not run alongside lookup: %g indexes recovered", recovered)
		}
		job, err := q.Read(t.Context(), "notify", healthy.ID)
		if err != nil || job.State != "done" || job.Fence != 1 {
			t.Fatalf("later-page job was not completed durably: %+v %v", job, err)
		}
		assertNotifyPermitsReleased(t, s)
	})
}

func TestNotificationCheckpointBoundsDiagnosticRead(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch=%t", batch), func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				s, _, holder := notificationLeaderFixture(t, dir)
				state := queueSweepCheckpoint{Status: workqueue.NewStatus(time.Now())}
				id := workqueue.ID("stalled-diagnosis")
				recordQueueStatusError(&state.Status, id, storage.ErrUnavailable)
				if err := s.saveQueueSweep(t.Context(), holder, "notify", state); err != nil {
					t.Fatal(err)
				}
				if batch {
					s.queueCheckpoints = &queueCheckpointBuffer{pending: make(map[string]*pendingQueueCheckpoint)}
				}
				wrapped := &notificationFollowupStore{Store: s.store, checkpointBlockKey: workqueue.Key("notify", id)}
				s.store = wrapped
				stop := startNotificationTestLeader(t, s, holder, unexpectedNotificationStep(t))
				defer stop()
				time.Sleep(12 * time.Second)
				synctest.Wait()
				stop()
				if len(wrapped.checkpointReads) != 1 || wrapped.checkpointReads[0] > 100*time.Millisecond {
					t.Fatalf("diagnosis consumed checkpoint time or repeated too early: %v", wrapped.checkpointReads)
				}
				got := readFollowupQueueSummary(t, s, batch)
				if got.ErrorEntity != id || got.ErrorRecovered || !got.CheckpointAt.After(state.Status.ErrorAt.Add(5*time.Second)) {
					t.Fatalf("checkpoint did not save across recurring turns: %+v", got)
				}
				assertNotifyPermitsReleased(t, s)
			})
		})
	}
}

func TestNotificationCheckpointKeepsSpecificRepairError(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch=%t", batch), func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				s, q, holder := notificationLeaderFixture(t, dir)
				job := enqueueRepairTestJob(t, q, "specific-repair-failure")
				if batch {
					s.queueCheckpoints = &queueCheckpointBuffer{pending: make(map[string]*pendingQueueCheckpoint)}
				}
				s.store = &notificationFollowupStore{Store: s.store, failLookup: true, failRepairKey: workqueue.Key("notify", job.ID)}
				stop := startNotificationTestLeader(t, s, holder, unexpectedNotificationStep(t))
				defer stop()
				time.Sleep(500 * time.Millisecond)
				synctest.Wait()
				stop()
				got := readFollowupQueueSummary(t, s, batch)
				if got.ErrorEntity != job.ID || got.ErrorClass != diagnosticReason(storage.ErrPermissionDenied) || got.ErrorRecovered {
					t.Fatalf("specific repair failure lost from checkpoint: %+v", got)
				}
				assertNotifyPermitsReleased(t, s)
			})
		})
	}
}

func unexpectedNotificationStep(t *testing.T) backgroundStep {
	return func(context.Context, *workqueue.Job) (any, bool, error) {
		t.Error("unexpected notification handler call")
		return nil, false, nil
	}
}

func readFollowupQueueSummary(t *testing.T, s *Service, batch bool) workqueue.Status {
	t.Helper()
	var entries map[string]queueCheckpointEntry
	if batch {
		if err := s.flushQueueCheckpoints(t.Context()); err != nil {
			t.Fatal(err)
		}
		var err error
		entries, _, err = inventory.Read[map[string]queueCheckpointEntry](t.Context(), s.store, queueBatchKey)
		if err != nil {
			t.Fatal(err)
		}
	}
	status, err := s.readQueueSummary(t.Context(), "notify", entries)
	if err != nil {
		t.Fatal(err)
	}
	return status
}

// The wrapper separates lookup failures from repair and checkpoint diagnosis.
type notificationFollowupStore struct {
	storage.Store
	early              map[string]bool
	failLookup         bool
	failRepairKey      string
	checkpointBlockKey string
	checkpointReads    []time.Duration
}

func (s *notificationFollowupStore) ListAfter(ctx context.Context, prefix, after string, limit int) ([]storage.Entry, error) {
	if s.failLookup && prefix == notificationIndexPrefixForTest {
		return nil, storage.ErrUnavailable
	}
	return storage.ScanAfter(ctx, s.Store, prefix, after, limit)
}

func (s *notificationFollowupStore) Get(ctx context.Context, key string) (storage.Object, error) {
	_, purpose := storageWorkLabels(ctx)
	if live, known := s.early[key]; known && purpose == "queue_poll" {
		if err := waitForTestStorage(ctx, 10*time.Millisecond); err != nil {
			return storage.Object{}, err
		}
		if !live {
			return storage.Object{}, storage.ErrUnavailable
		}
	}
	if key == s.failRepairKey && purpose == "notify_repair" {
		return storage.Object{}, storage.ErrPermissionDenied
	}
	diagnostic, _ := ctx.Value(diagnosticContextKey{}).(backgroundDiagnosticContext)
	if key == s.checkpointBlockKey && diagnostic.Scope == "checkpoint" {
		start := time.Now()
		<-ctx.Done()
		s.checkpointReads = append(s.checkpointReads, time.Since(start))
		return storage.Object{}, ctx.Err()
	}
	return s.Store.Get(ctx, key)
}
