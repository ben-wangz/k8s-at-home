package app

import (
	"context"
	"registry-hub/internal/diagnostics"
	"registry-hub/internal/scheduler"
	"time"
)

const (
	cleanupQueueAlertAge      = time.Minute
	cleanupQueueAlertCooldown = 5 * time.Minute
)

func (s *Service) runBackgroundScheduler(ctx context.Context) {
	pace := time.NewTicker(100 * time.Millisecond)
	defer pace.Stop()
	observe := time.NewTicker(time.Second)
	defer observe.Stop()
	var alert cleanupQueueAlert
	for {
		select {
		case <-ctx.Done():
			return
		case <-pace.C:
			s.backgroundScheduler.Tick()
		case now := <-observe.C:
			s.backgroundScheduler.ResourceChanged()
			status := s.backgroundScheduler.Status(scheduler.Cleanup)
			if event, changed := alert.observe(now, status.OldestWait); changed {
				s.emitDiagnosticEvent(event)
			}
		}
	}
}

type cleanupQueueAlert struct {
	active    bool
	canOpenAt time.Time
}

func (a *cleanupQueueAlert) observe(now time.Time, age time.Duration) (diagnostics.Event, bool) {
	overdue := age >= cleanupQueueAlertAge
	if a.active == overdue || overdue && now.Before(a.canOpenAt) {
		return diagnostics.Event{}, false
	}
	a.active = overdue
	result, reason := "recovered", "cleanup_queue_wait_recovered"
	if overdue {
		a.canOpenAt = now.Add(cleanupQueueAlertCooldown)
		result, reason = "deferred", "cleanup_queue_wait_overdue"
	}
	seconds := age.Seconds()
	return diagnostics.Event{
		OccurredAt: now.UTC(), Component: "background", Operation: "cleanup_scheduler",
		Stage: "admission", Result: result, Reason: reason, AdmissionWaitSeconds: &seconds,
	}, true
}
