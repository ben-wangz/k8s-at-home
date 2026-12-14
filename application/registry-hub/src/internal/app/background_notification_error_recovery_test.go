package app

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
)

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
