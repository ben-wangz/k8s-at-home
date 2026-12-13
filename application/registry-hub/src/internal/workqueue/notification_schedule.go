package workqueue

import (
	"context"
	"errors"
	"fmt"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"strconv"
	"strings"
	"time"
)

const notificationSchedulePrefix = Prefix + "runnable/notify/"

func (job Job) notificationScheduleKey() string {
	if job.Kind != "notify" || job.Version == "" {
		return ""
	}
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
		return ""
	}
	if job.NextAttemptAt.After(at) {
		at = job.NextAttemptAt
	}
	return fmt.Sprintf("%s%020d/%s/%s", notificationSchedulePrefix, max(0, at.UnixNano()), job.ID, ID(job.Version))
}

func (q Queue) RepairNotificationSchedule(ctx context.Context, job Job) error {
	key := job.notificationScheduleKey()
	if key == "" {
		return nil
	}
	if _, err := q.Store.Head(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	return q.putNotificationSchedule(ctx, key)
}

func (q Queue) putNotificationSchedule(ctx context.Context, key string) error {
	if err := inventory.ValidateWriteGuard(ctx); err != nil {
		return err
	}
	_, err := q.Store.Put(ctx, key, strings.NewReader("{}"), 2, storage.PutOptions{IfAbsent: true})
	if errors.Is(err, storage.ErrAlreadyExists) || errors.Is(err, storage.ErrConditionFailed) {
		return nil
	}
	return err
}

func (q Queue) updateNotificationSchedule(ctx context.Context, job *Job) {
	previous, current := job.scheduleKey, job.notificationScheduleKey()
	job.scheduleKey = current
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
	after      string
	entries    []storage.Entry
	SkippedKey string
	SkippedErr error
}

func (scan *NotificationScan) More() bool { return len(scan.entries) > 0 || scan.after != "" }

// RevisitHead checks for earlier inserts after the current page (at most 32 entries).
// Rewind after a durable advance so a page of failing jobs can still be skipped.
func (scan *NotificationScan) RevisitHead() { scan.after = "" }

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
			if job.ID != "" {
				if scheduledAt.After(now) {
					scan.entries, scan.after = nil, ""
					return Job{}, scheduledAt, nil
				}
				return job, time.Time{}, nil
			}
		}
		if ctx.Err() != nil || scan.after == "" {
			return Job{}, time.Time{}, ctx.Err()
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
		if err == nil && job.notificationScheduleKey() == entry.Key {
			nanos, _ := strconv.ParseInt(parts[0], 10, 64) // The full key matched a formatted timestamp.
			return job, time.Unix(0, nanos), nil
		}
	}
	return Job{}, time.Time{}, q.removeNotificationSchedule(ctx, entry)
}
