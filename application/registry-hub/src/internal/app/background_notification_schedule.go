package app

import (
	"context"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
	"strings"
	"time"
)

func (s *Service) repairNotificationQueue(ctx context.Context, q workqueue.Queue, cursor *inventory.Cursor, status *workqueue.Status) error {
	var lastErr error
	for i := 0; i < 32 && ctx.Err() == nil; i++ {
		entry, ok, err := cursor.Peek(ctx, s.store, workqueue.Prefix+"jobs/notify/", 32)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		cursor.Advance()
		id := strings.TrimSuffix(strings.TrimPrefix(entry.Key, workqueue.Prefix+"jobs/notify/"), ".json")
		job, err := q.Read(ctx, "notify", id)
		if err == nil {
			status.Add(job)
			if job.State == "done" {
				err = q.Archive(ctx, job)
			} else {
				err = q.RepairNotificationSchedule(ctx, job)
			}
		}
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			lastErr = err
		}
	}
	return lastErr
}

func nextNotificationPoll(now, due, repair time.Time) time.Time {
	next := now.Add(5 * time.Second) // Discover changes by another process without a local signal.
	if !due.IsZero() && due.Before(next) {
		next = due
	}
	if repair.Before(next) {
		next = repair
	}
	return next
}

func (s *Service) recordNotificationScanIssue(status *workqueue.Status, scan workqueue.NotificationScan) {
	if status.ErrorEntity != scan.SkippedKey || time.Since(status.ErrorAt) >= time.Minute {
		s.backgroundEvent("notify", "index_entry_deferred", scan.SkippedErr)
		status.ErrorAt, status.ErrorClass, status.ErrorEntity = time.Now().UTC(), diagnosticReason(scan.SkippedErr), scan.SkippedKey
	}
}

func notificationQueueTurn(found bool, err error, scan *workqueue.NotificationScan, due, repair time.Time) (time.Time, bool) {
	now := time.Now()
	switch {
	case found:
		return time.Time{}, false
	case err != nil:
		return now.Add(time.Second), false
	case scan.More() || !now.Before(repair):
		return time.Time{}, false
	case scan.SkippedErr != nil:
		return nextNotificationPoll(now, due, now.Add(time.Second)), false
	default:
		return nextNotificationPoll(now, due, repair), true
	}
}
