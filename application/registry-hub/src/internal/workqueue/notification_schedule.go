package workqueue

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
)

const notificationSchedulePrefix = Prefix + "runnable/notify/"

type notificationScheduleIdentity struct {
	At         time.Time `json:"at"`
	Generation string    `json:"generation"`
}

// NotificationDue reflects the latest job state, independent of its index position.
func (job Job) NotificationDue() time.Time {
	var at time.Time
	switch job.State {
	case "pending", "retry_wait":
		at = job.RunnableAt
		if at.IsZero() {
			at = job.EnqueuedAt
		}
		if at.IsZero() {
			at = job.CreatedAt
		}
	case "running":
		at = job.LeaseUntil
	default:
		return time.Time{}
	}
	if job.NextAttemptAt.After(at) {
		at = job.NextAttemptAt
	}
	return at
}

func (job Job) notificationScheduleIdentity() *notificationScheduleIdentity {
	if job.Kind != "notify" || job.State != "pending" && job.State != "retry_wait" && job.State != "running" {
		return nil
	}
	if job.NotificationSchedule != nil {
		return job.NotificationSchedule
	}
	if job.Version == "" {
		return nil
	}
	// Legacy jobs keep their old key until their next scheduling transition.
	return &notificationScheduleIdentity{At: job.NotificationDue(), Generation: ID(job.Version)}
}

func (job *Job) prepareNotificationSchedule() {
	if job.Kind != "notify" {
		return
	}
	switch job.State {
	case "pending", "retry_wait":
		// A new scheduling cycle must never reuse a key a stale worker can remove.
		job.NotificationSchedule = &notificationScheduleIdentity{At: job.NotificationDue(), Generation: ID(rand.Text())}
	case "running":
		job.NotificationSchedule = job.notificationScheduleIdentity()
	default:
		job.NotificationSchedule = nil
	}
}

func (job Job) notificationScheduleKey() string {
	if schedule := job.notificationScheduleIdentity(); schedule != nil {
		return fmt.Sprintf("%s%020d/%s/%s", notificationSchedulePrefix, max(0, schedule.At.UnixNano()), job.ID, schedule.Generation)
	}
	return ""
}

func (q Queue) RepairNotificationSchedule(ctx context.Context, job Job) error {
	_, err := q.RepairNotificationScheduleResult(ctx, job)
	return err
}

// RepairNotificationScheduleResult reports whether this call inserted the missing index.
func (q Queue) RepairNotificationScheduleResult(ctx context.Context, job Job) (bool, error) {
	key := job.notificationScheduleKey()
	if key == "" {
		return false, nil
	}
	if _, err := q.Store.Head(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	return q.insertNotificationSchedule(ctx, key)
}

func (q Queue) putNotificationSchedule(ctx context.Context, key string) error {
	_, err := q.insertNotificationSchedule(ctx, key)
	return err
}

func (q Queue) insertNotificationSchedule(ctx context.Context, key string) (bool, error) {
	if err := inventory.ValidateWriteGuard(ctx); err != nil {
		return false, err
	}
	_, err := q.Store.Put(ctx, key, strings.NewReader("{}"), 2, storage.PutOptions{IfAbsent: true})
	if errors.Is(err, storage.ErrAlreadyExists) || errors.Is(err, storage.ErrConditionFailed) {
		return false, nil
	}
	return err == nil, err
}

func (q Queue) updateNotificationSchedule(ctx context.Context, job *Job) {
	previous, current := job.scheduleKey, job.notificationScheduleKey()
	job.scheduleKey = current
	if previous == current {
		return
	}
	if current != "" {
		if err := q.putNotificationSchedule(ctx, current); err != nil {
			return // The durable job can be reindexed by the repair sweep.
		}
	}
	if previous != "" && previous != current {
		if entry, err := q.Store.Head(ctx, previous); err == nil {
			_ = q.removeNotificationSchedule(ctx, entry)
		}
	}
}

func (q Queue) removeNotificationSchedule(ctx context.Context, entry storage.Entry) error {
	if entry.Version == "" {
		listed := entry
		var err error
		entry, err = q.Store.Head(ctx, listed.Key)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if listed.MetadataFingerprint != "" && entry.MetadataFingerprint != listed.MetadataFingerprint {
			return nil // The listed file was replaced before its version could be read.
		}
		if entry.Version == "" {
			return storage.ErrUnavailable
		}
	}
	if err := inventory.ValidateWriteGuard(ctx); err != nil {
		return err
	}
	err := q.Store.DeleteIfMatch(ctx, entry.Key, entry.Version)
	if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrConditionFailed) {
		return nil
	}
	return err
}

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
