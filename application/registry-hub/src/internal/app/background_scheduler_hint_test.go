package app

import (
	"context"
	"registry-hub/internal/scheduler"
	"testing"
	"time"
)

func TestBackgroundWakePromotesIdleAdmissionBeforeAndAfterEnqueue(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(map[bool]string{true: "before", false: "after"}[before], func(t *testing.T) {
			queue := scheduler.New(1, 1, false)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			release, _ := queue.Acquire(ctx, scheduler.Request{})
			defer release()
			maintenance := queueTestAdmission(ctx, queue, scheduler.Request{})
			waitForAdmissionQueue(t, queue, 1)
			hint := make(chan struct{}, 1)
			service := &Service{backgroundScheduler: queue, backgroundReady: map[string]chan struct{}{"execution": hint}}
			if before {
				service.signalBackgroundQueue("execution")
			}
			result := queueTestAdmission(ctx, queue, scheduler.Request{Key: "execution", Wake: hint})
			waitForAdmissionQueue(t, queue, 2)
			if !before {
				service.signalBackgroundQueue("execution")
			}
			release()
			awaitAdmission(t, result)()
			awaitAdmission(t, maintenance)()
		})
	}
}

func waitForAdmissionQueue(t *testing.T, queue *scheduler.Scheduler, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		n := queue.Status(scheduler.Ordinary).Pending
		if n == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("worker did not queue for admission")
}

func queueTestAdmission(ctx context.Context, queue *scheduler.Scheduler, request scheduler.Request) <-chan func() {
	result := make(chan func(), 1)
	go func() {
		release, _ := queue.Acquire(ctx, request)
		result <- release
	}()
	return result
}

func awaitAdmission(t *testing.T, result <-chan func()) func() {
	t.Helper()
	select {
	case release := <-result:
		if release != nil {
			return release
		}
		t.Fatal("admission was cancelled")
	case <-time.After(time.Second):
		t.Fatal("admission stalled")
	}
	return nil
}
