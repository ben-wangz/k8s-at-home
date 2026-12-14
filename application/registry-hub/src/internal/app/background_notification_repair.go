package app

import (
	"context"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
	"strings"
	"time"
)

func (b *notificationRepairBudget) traverse(ctx context.Context, s *Service, q workqueue.Queue, cursor *inventory.Cursor, status *workqueue.Status, softUntil time.Time) error {
	ctx = context.WithValue(ctx, storagePurposeKey{}, "notify_repair")
	var lastErr error
	for i := 0; i < notificationRepairEntries && (i == 0 || time.Now().Before(softUntil)); i++ {
		if err := ctx.Err(); err != nil {
			return errors.Join(lastErr, err)
		}
		entry, ok, err := cursor.Peek(ctx, s.store, notificationJobPrefix, 32)
		if err != nil {
			s.metrics.notificationRepairEvent("deferred")
			return errors.Join(lastErr, err)
		}
		if !ok {
			b.retryEntry = false
			break
		}
		id := strings.TrimSuffix(strings.TrimPrefix(entry.Key, notificationJobPrefix), ".json")
		extended := b.retryEntry
		duration := notificationRepairEntryTime
		if extended {
			duration = notificationRepairRetryTime
			s.metrics.notificationRepairEvent("entry_retry")
		}
		s.metrics.notificationRepairEvent("entry")
		entryCtx, cancel := context.WithTimeout(ctx, duration)
		job, created, err := s.repairNotificationEntry(entryCtx, q, id)
		entryTimeout := errors.Is(err, context.DeadlineExceeded) && entryCtx.Err() == context.DeadlineExceeded
		cancel()
		if created && !job.NotificationDue().After(time.Now()) {
			b.dueIndexRecovered = true
		}
		if err != nil {
			s.metrics.notificationRepairEvent("deferred")
			lastErr = err
			recordQueueStatusError(status, id, err)
		}
		if ctx.Err() != nil || errors.Is(err, lease.ErrLost) {
			return errors.Join(lastErr, ctx.Err())
		}
		if !extended && entryTimeout {
			// Keep the cursor on this entry for one longer attempt on a fresh permit.
			b.retryEntry = true
			return lastErr
		}
		b.retryEntry = false
		if job.ID != "" {
			status.Add(job)
		}
		cursor.Advance()
		if extended || cursor.Done {
			break
		}
	}
	return lastErr
}

func (s *Service) repairNotificationEntry(ctx context.Context, q workqueue.Queue, id string) (workqueue.Job, bool, error) {
	job, err := q.Read(ctx, "notify", id)
	if errors.Is(err, storage.ErrNotFound) {
		return workqueue.Job{}, false, nil
	}
	if err != nil {
		return workqueue.Job{}, false, err
	}
	if job.State == "done" {
		return job, false, q.Archive(ctx, job)
	}
	created, err := q.RepairNotificationScheduleResult(ctx, job)
	if created {
		s.metrics.notificationRepairEvent("index_recovered")
	}
	return job, created, err
}
