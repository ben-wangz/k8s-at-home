package app

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"registry-hub/internal/lease"
	"registry-hub/internal/scheduler"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
)

func TestNotificationRepairReservesAfterPartialUnitTimeouts(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s, q, holder := notificationLeaderFixture(t, dir)
		s.metrics = newMetrics()
		s.backgroundScheduler = scheduler.New(1, 1, true)
		var ids []string
		for i := range 5 {
			ids = append(ids, enqueueRepairTestJob(t, q, fmt.Sprint(i)).ID)
		}
		slices.Sort(ids)
		missing := ids[0]
		removeRepairTestIndex(t, q, missing)
		var budgets []time.Duration
		var seen []string
		var lookupsAtRepair []int
		testStart := time.Now()
		s.store = &repairBudgetTestStore{Store: s.store, read: func(ctx context.Context, key string) error {
			if key != workqueue.Key("notify", missing) {
				return nil
			}
			deadline, _ := ctx.Deadline()
			budgets = append(budgets, time.Until(deadline))
			t.Logf("repair at %s", time.Since(testStart))
			lookupsAtRepair = append(lookupsAtRepair, len(seen))
			return waitForTestStorage(ctx, 400*time.Millisecond)
		}}
		completed := make(chan struct{}, 1)
		stop := startNotificationTestLeader(t, s, holder, func(ctx context.Context, job *workqueue.Job) (any, bool, error) {
			seen = append(seen, job.ID)
			t.Logf("lookup at %s", time.Since(testStart))
			if len(seen) <= 2 {
				deadline, _ := ctx.Deadline()
				time.Sleep(time.Until(deadline) - 200*time.Millisecond)
			}
			if job.ID == missing {
				completed <- struct{}{}
			}
			return nil, true, nil
		})
		defer stop()
		time.Sleep(time.Second)
		s.backgroundScheduler.Tick()
		for range 2 {
			time.Sleep(16500 * time.Millisecond) // The 15s unit and 1s repair backoff both expire.
			s.backgroundScheduler.Tick()
		}
		for range 5 {
			time.Sleep(500 * time.Millisecond)
			s.backgroundScheduler.Tick()
		}
		select {
		case <-completed:
		default:
			t.Fatal("two partial timeouts did not reserve repair and drain the missing job")
		}
		synctest.Wait()
		stop()
		if len(budgets) != 3 || budgets[0] != 200*time.Millisecond || budgets[1] != 200*time.Millisecond || budgets[2] != time.Second {
			t.Fatalf("expected two residual waits followed by a fresh permit, got %v", budgets)
		}
		if len(seen) != len(ids) || !slices.Equal(lookupsAtRepair, []int{1, 2, 2}) || repairBudgetEvents(t, s, "slice_budget_exhausted") != 2 {
			t.Fatalf("did not resume lookup and drain after the reservation: handled=%v lookup_counts=%v exhaustion=%g", seen, lookupsAtRepair, repairBudgetEvents(t, s, "slice_budget_exhausted"))
		}
		job, err := q.Read(t.Context(), "notify", missing)
		if err != nil || job.State != "done" || job.Fence != 1 {
			t.Fatalf("recovered job did not finish exactly once: %+v %v", job, err)
		}
		assertNotifyPermitsReleased(t, s)
	})
}

func TestNotificationRepairExtendedAttemptAndImmediateDiscovery(t *testing.T) {
	for _, delay := range []time.Duration{0, 1250 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				s, q, holder := notificationLeaderFixture(t, dir)
				s.metrics = newMetrics()
				job := enqueueRepairTestJob(t, q, "only-missing")
				removeRepairTestIndex(t, q, job.ID)
				wrapped := &slowRepairIndexStore{Store: s.store, delay: delay}
				s.store = wrapped
				handled := make(chan time.Time, 1)
				stop := startNotificationTestLeader(t, s, holder, func(_ context.Context, got *workqueue.Job) (any, bool, error) {
					if got.ID != job.ID {
						t.Errorf("claimed %s, want %s", got.ID, job.ID)
					}
					handled <- time.Now()
					return nil, true, nil
				})
				defer stop()
				select {
				case at := <-handled:
					if wrapped.indexWritten.IsZero() || at.Sub(wrapped.indexWritten) != 0 {
						t.Fatalf("claim at %v did not immediately discover the index written at %v", at, wrapped.indexWritten)
					}
				case <-time.After(4 * time.Second):
					t.Fatal("the only missing index did not recover and drain")
				}
				synctest.Wait()
				stop()
				if delay > 0 && (len(wrapped.heads) != 2 || wrapped.heads[1].Sub(wrapped.heads[0]) < 2*time.Second || repairBudgetEvents(t, s, "entry_retry") != 1) {
					t.Fatalf("slow entry retry count or error backoff was incorrect: %v", wrapped.heads)
				}
				assertNotifyPermitsReleased(t, s)
			})
		})
	}
}

func TestNotificationRepairTakeoverIgnoresLookupOnlyFailures(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch=%t", batch), func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				s, q, holder := notificationLeaderFixture(t, dir)
				s.metrics = newMetrics()
				ctx := t.Context()
				for i := range 20 {
					enqueueRepairTestJob(t, q, fmt.Sprint(i))
				}
				state := queueSweepCheckpoint{Status: workqueue.NewStatus(time.Now())}
				var budget notificationRepairBudget
				if err := budget.run(ctx, ctx, s, q, &state.Cursor, &state.Status); err != nil || state.Cursor.Entities != 16 {
					t.Fatalf("fixture did not establish a partial traversal: %+v %v", state.Cursor, err)
				}
				state.ScanFailed, state.RepairFailed = true, &budget.round.failed
				if batch {
					s.queueCheckpoints = &queueCheckpointBuffer{pending: make(map[string]*pendingQueueCheckpoint)}
					s.stageQueueSweep("notify", holder, state)
					if err := s.flushQueueCheckpoints(ctx); err != nil {
						t.Fatal(err)
					}
				} else if err := s.saveQueueSweep(ctx, holder, "notify", state); err != nil {
					t.Fatal(err)
				}
				manager := lease.NewManager(s.store)
				if err := manager.Release(ctx, holder); err != nil {
					t.Fatal(err)
				}
				replacement, err := manager.Acquire(ctx, "notify-test", "replacement", 3*time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				s.metrics = newMetrics()
				s.store = failingRunnableLookup{Store: s.store}
				stop := startNotificationTestLeader(t, s, replacement, func(context.Context, *workqueue.Job) (any, bool, error) {
					t.Error("unavailable runnable list admitted a job")
					return nil, false, nil
				})
				defer stop()
				time.Sleep(59 * time.Second)
				synctest.Wait()
				p := s.metrics.backgroundProgress
				if histogramSamples(t, p.repairDuration, "complete") != 1 || histogramSamples(t, p.repairDuration, "failed") != 0 {
					t.Fatal("lookup errors polluted the resumed repair outcome or its 60-second interval")
				}
				time.Sleep(3 * time.Second)
				synctest.Wait()
				stop()
				if histogramSamples(t, p.repairDuration, "complete") != 2 {
					t.Fatal("repair did not complete another healthy round after the 60-second interval")
				}
				assertNotifyPermitsReleased(t, s)
			})
		})
	}
}

func TestNotificationRepairErrorRecoveryAcceptsLegacyKeys(t *testing.T) {
	_, q, _ := notificationLeaderFixture(t, t.TempDir())
	job := enqueueRepairTestJob(t, q, "receipt")
	indices, err := storage.ScanAfter(t.Context(), q.Store, notificationIndexPrefixForTest, "", 2)
	if err != nil || len(indices) != 1 {
		t.Fatalf("read fixture index: %v %v", indices, err)
	}
	job, err = q.Claim(t.Context(), job)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Finish(t.Context(), &job, nil, true, nil); err != nil {
		t.Fatal(err)
	}
	if err := q.Archive(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	for _, entity := range []string{job.ID, workqueue.Key("notify", job.ID), indices[0].Key} {
		old := workqueue.NewStatus(time.Now())
		recordQueueStatusError(&old, entity, storage.ErrUnavailable)
		status := old
		var recovery queueStatusErrorRecovery
		recovery.recover(t.Context(), q, "notify", &status, old)
		if !status.ErrorRecovered {
			t.Fatalf("did not resolve completed job/receipt for %q", entity)
		}
		status.ErrorPhase = 3
		recordQueueStatusError(&status, entity, storage.ErrUnavailable)
		if status.ErrorRecovered || status.ErrorPhase != 0 {
			t.Fatalf("new error inherited a recovered status: %+v", status)
		}
	}
}

type slowRepairIndexStore struct {
	storage.Store
	delay        time.Duration
	heads        []time.Time
	indexWritten time.Time
}

func (s *slowRepairIndexStore) Head(ctx context.Context, key string) (storage.Entry, error) {
	if _, purpose := storageWorkLabels(ctx); purpose == "notify_repair" && strings.HasPrefix(key, notificationIndexPrefixForTest) {
		s.heads = append(s.heads, time.Now())
		if err := waitForTestStorage(ctx, s.delay); err != nil {
			return storage.Entry{}, err
		}
	}
	return s.Store.Head(ctx, key)
}

func (s *slowRepairIndexStore) Put(ctx context.Context, key string, body io.Reader, size int64, opts storage.PutOptions) (storage.Entry, error) {
	entry, err := s.Store.Put(ctx, key, body, size, opts)
	if _, purpose := storageWorkLabels(ctx); purpose == "notify_repair" && err == nil && strings.HasPrefix(key, notificationIndexPrefixForTest) {
		s.indexWritten = time.Now()
	}
	return entry, err
}

func waitForTestStorage(ctx context.Context, delay time.Duration) error {
	if delay == 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}
