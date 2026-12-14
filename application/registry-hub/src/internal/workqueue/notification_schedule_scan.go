package workqueue

import (
	"context"
	"errors"
	"strings"
	"time"

	"registry-hub/internal/storage"
)

type NotificationScan struct {
	after         string
	entries       []storage.Entry
	leaseDue      time.Time
	repairRevisit bool
	SkippedKey    string
	SkippedErr    error
}

func (scan *NotificationScan) finish(due time.Time) time.Time {
	if !scan.leaseDue.IsZero() && (due.IsZero() || scan.leaseDue.Before(due)) {
		due = scan.leaseDue
	}
	scan.entries, scan.after, scan.leaseDue = nil, "", time.Time{}
	return due
}

func (scan *NotificationScan) More() bool { return len(scan.entries) > 0 || scan.after != "" }

// RevisitHead checks for earlier inserts after the current page (at most 32 entries).
// Rewind after a durable advance so a page of failing jobs can still be skipped.
func (scan *NotificationScan) RevisitHead() { scan.after = "" }

// RevisitAfterRepair requests a fresh pass after the current continuation has drained.
// A repair on every permit must not keep the current pass from reaching later keys.
func (scan *NotificationScan) RevisitAfterRepair(repaired bool) bool {
	scan.repairRevisit = scan.repairRevisit || repaired
	if scan.More() || !scan.repairRevisit {
		return false
	}
	scan.repairRevisit = false
	return true
}

func (q Queue) NextNotification(ctx context.Context, now time.Time, scan *NotificationScan) (Job, time.Time, error) {
	const pageSize = 32
	scan.SkippedKey, scan.SkippedErr = "", nil
	for pages := 0; ; {
		if err := ctx.Err(); err != nil {
			return Job{}, time.Time{}, err
		}
		if len(scan.entries) == 0 {
			if pages == 4 {
				return Job{}, time.Time{}, nil
			}
			entries, err := storage.ScanAfter(ctx, q.Store, notificationSchedulePrefix, scan.after, pageSize)
			if err != nil {
				return Job{}, time.Time{}, err
			}
			pages++
			scan.entries, scan.after = entries, ""
			if len(entries) == pageSize {
				scan.after = entries[len(entries)-1].Key
			}
		}
		for len(scan.entries) > 0 && ctx.Err() == nil {
			entry := scan.entries[0]
			readCtx, cancel := context.WithTimeout(ctx, time.Second)
			job, scheduledAt, err := q.readNotificationSchedule(readCtx, entry)
			cancel()
			if ctx.Err() != nil {
				break // Retry this entry at the next admitted unit.
			}
			scan.entries = scan.entries[1:]
			if err != nil && scan.SkippedErr == nil {
				scan.SkippedKey, scan.SkippedErr = entry.Key, err
			}
			if job.ID == "" {
				continue
			}
			if !scheduledAt.After(now) {
				return job, time.Time{}, nil
			}
			// Later keys cannot be due before this position. A live claim
			// at an older position must instead be skipped without removal.
			if indexAt := job.notificationScheduleIdentity().At; indexAt.After(now) {
				return Job{}, scan.finish(indexAt), nil
			}
			if scan.leaseDue.IsZero() || scheduledAt.Before(scan.leaseDue) {
				scan.leaseDue = scheduledAt
			}
		}
		if err := ctx.Err(); err != nil {
			return Job{}, time.Time{}, err
		}
		if scan.after == "" {
			return Job{}, scan.finish(time.Time{}), nil
		}
	}
}

func (q Queue) readNotificationSchedule(ctx context.Context, entry storage.Entry) (Job, time.Time, error) {
	parts := strings.Split(strings.TrimPrefix(entry.Key, notificationSchedulePrefix), "/")
	if len(parts) == 3 && len(parts[0]) == 20 && len(parts[1]) == 64 && len(parts[2]) == 64 {
		job, err := q.Read(ctx, "notify", parts[1])
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return Job{}, time.Time{}, err
		}
		if err == nil && job.scheduleKey == entry.Key {
			due := job.NotificationDue()
			if at := job.notificationScheduleIdentity().At; at.After(due) {
				due = at
			}
			return job, due, nil
		}
	}
	return Job{}, time.Time{}, q.removeNotificationSchedule(ctx, entry)
}
