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
