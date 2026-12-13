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
	if err := inventory.ValidateWriteGuard(ctx); err != nil {
		return err
	}
	err := q.Store.DeleteIfMatch(ctx, entry.Key, entry.Version)
	if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrConditionFailed) {
		return nil
	}
	return err
}

func (q Queue) NextNotification(ctx context.Context, now time.Time) (Job, time.Time, error) {
	entries, err := storage.ScanAfter(ctx, q.Store, notificationSchedulePrefix, "", 32)
	if err != nil {
		return Job{}, time.Time{}, err
	}
	for _, entry := range entries {
		parts := strings.Split(strings.TrimPrefix(entry.Key, notificationSchedulePrefix), "/")
		if len(parts) == 3 && len(parts[0]) == 20 && len(parts[1]) == 64 && len(parts[2]) == 64 {
			job, err := q.Read(ctx, "notify", parts[1])
			if err != nil && !errors.Is(err, storage.ErrNotFound) && !errors.Is(err, storage.ErrCorruptObject) {
				return Job{}, time.Time{}, err
			}
			if err == nil && job.notificationScheduleKey() == entry.Key {
				nanos, _ := strconv.ParseInt(parts[0], 10, 64) // The full key matched a formatted timestamp.
				if at := time.Unix(0, nanos); at.After(now) {
					return Job{}, at, nil
				}
				return job, time.Time{}, nil
			}
		}
		if err := q.removeNotificationSchedule(ctx, entry); err != nil {
			return Job{}, time.Time{}, err
		}
	}
	return Job{}, time.Time{}, nil
}
