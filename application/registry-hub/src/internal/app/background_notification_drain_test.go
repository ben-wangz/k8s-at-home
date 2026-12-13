package app

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"registry-hub/internal/lease"
	"registry-hub/internal/scheduler"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
	"registry-hub/internal/workqueue"
)

func TestNotificationLeaderDrainsWithoutSignalsAndReadmitsFairly(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		const count = 40
		s, q, holder := notificationLeaderFixture(t, dir)
		for i := range count {
			if _, err := q.Enqueue(t.Context(), "notify", fmt.Sprint(i), "payload", time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		started := make(chan workqueue.Job, count)
		finishFirst := make(chan struct{})
		first := true
		start := time.Now()
		stop := startNotificationTestLeader(t, s, holder, func(ctx context.Context, job *workqueue.Job) (any, bool, error) {
			started <- *job
			if first {
				first = false
				select {
				case <-finishFirst:
				case <-ctx.Done():
					return nil, false, ctx.Err()
				}
			}
			return nil, true, nil
		})
		defer stop()
		jobs := []workqueue.Job{<-started}
		competing := make(chan func(), 1)
		go func() {
			release, ok := s.backgroundScheduler.Acquire(t.Context(), scheduler.Request{Key: "wake_root"})
			if ok {
				competing <- release
			}
		}()
		synctest.Wait() // The contender is queued while the notification still holds its permit.
		close(finishFirst)
		select {
		case release := <-competing:
			release()
		case <-started:
			t.Fatal("notification bypassed the already queued worker")
		}
		for len(jobs) < count {
			jobs = append(jobs, <-started)
		}
		synctest.Wait()
		elapsed := time.Since(start)
		if elapsed >= time.Second {
			t.Fatalf("drain of %d jobs took %s with a free scheduler instead of one initial 200ms delay", count, elapsed)
		}
		t.Logf("drained %d jobs in %s of scheduler time without wake signals", count, elapsed)
		for _, job := range jobs {
			saved, err := q.Read(t.Context(), job.Kind, job.ID)
			if err != nil || saved.State != "done" || saved.Fence != 1 {
				t.Fatalf("job %s did not complete once: state=%s fence=%d err=%v", job.ID, saved.State, saved.Fence, err)
			}
		}
	})
}

func TestNotificationLeaderRediscoversMissedWakeAndRespectsRetry(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s, q, holder := notificationLeaderFixture(t, dir)
		started := make(chan workqueue.Job, 2)
		stop := startNotificationTestLeader(t, s, holder, func(_ context.Context, job *workqueue.Job) (any, bool, error) {
			started <- *job
			if job.Fence == 1 {
				return nil, false, storage.ErrUnavailable
			}
			return nil, true, nil
		})
		defer stop()
		time.Sleep(time.Second) // The leader is already idle and watches no signal from q.
		queued, err := q.Enqueue(t.Context(), "notify", "missed", "payload", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		select {
		case first := <-started:
			if first.ID != queued.ID || first.Fence != 1 || time.Since(queued.RunnableAt) <= 0 {
				t.Fatalf("unexpected first attempt: %+v", first)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("indexed work was not rediscovered without a wake")
		}
		synctest.Wait()
		retry, err := q.Read(t.Context(), queued.Kind, queued.ID)
		if err != nil || retry.State != "retry_wait" || !retry.NextAttemptAt.After(time.Now()) {
			t.Fatalf("retry not persisted: %+v %v", retry, err)
		}
		select {
		case second := <-started:
			if second.ID != queued.ID || second.Fence != 2 || time.Now().Before(retry.NextAttemptAt) {
				t.Fatalf("retry started too early or without a new fence: %+v", second)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("retry deadline was missed")
		}
	})
}

func notificationLeaderFixture(t *testing.T, dir string) (*Service, workqueue.Queue, lease.Lease) {
	t.Helper()
	store, err := filesystem.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s := &Service{
		store: store, instanceID: "notify-test", backgroundScheduler: scheduler.New(1, 1, false),
		backgroundReady: map[string]chan struct{}{"notify": make(chan struct{}, 1)},
	}
	holder, err := lease.NewManager(store).Acquire(t.Context(), "notify-test", s.instanceID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return s, workqueue.Queue{Store: store}, holder
}

func startNotificationTestLeader(t *testing.T, s *Service, holder lease.Lease, step backgroundStep) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runBackgroundQueueLeader(ctx, holder, "notify", step)
	}()
	return func() { cancel(); <-done }
}
