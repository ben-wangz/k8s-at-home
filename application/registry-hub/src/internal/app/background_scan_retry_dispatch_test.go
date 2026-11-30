package app

import (
	"context"
	"testing"
	"time"

	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
)

func TestDueRetryDispatchesWhenScheduleProbeFailsButStatusFindsIt(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	kind := "receipt_cleanup"
	entry, err := putSourceSweepFixture(ctx, f.service.store, "test/receipts/due.json", []byte("receipt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.enqueueSourceSweepRetry(ctx, kind, entry, storage.ErrTimeout, 1, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	faults := &retryStatusFailureStore{Store: f.service.store}
	faults.failScheduleList.Store(true)
	f.service.store = faults
	manager := lease.NewManager(f.service.store)
	holder, err := manager.Acquire(ctx, "background/source/"+kind, "retry-status-test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Release(ctx, holder)
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	dispatched := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.service.runSourceSweepStateLeader(bounded, holder, kind, "test/receipts/", func(context.Context, storage.Entry, *sourceSweepCheckpoint) error {
			dispatched <- struct{}{}
			return nil
		}, nil)
	}()
	select {
	case <-dispatched:
	case <-bounded.Done():
		t.Error("retry was not dispatched after status found the due record")
	}
	cancel()
	<-done
	if faults.scheduleListCalls.Load() == 0 {
		t.Fatal("test did not exercise a failed schedule probe")
	}
}
