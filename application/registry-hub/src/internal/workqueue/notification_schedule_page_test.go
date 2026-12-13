package workqueue

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
)

func TestNotificationScheduleRevisitsHeadAfterOnePage(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir()
	base, err := filesystem.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	other, err := filesystem.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	store := &countingNotificationStore{Store: base}
	q, peer := Queue{Store: store}, Queue{Store: other}
	now := time.Now().UTC()
	start := now.Add(-time.Hour)
	jobs := make([]Job, 34)
	for i := range jobs {
		jobs[i] = seedLegacyNotification(t, q, fmt.Sprint(i), start.Add(time.Duration(i)*time.Second))
		if err := q.RepairNotificationSchedule(ctx, jobs[i]); err != nil {
			t.Fatal(err)
		}
	}
	var scan NotificationScan
	finishScheduledNotification(t, q, &scan, now, jobs[0].ID)

	// Another instance changes a cached candidate's version and inserts a new head.
	first := seedLegacyNotification(t, peer, "earlier", start.Add(-time.Second))
	if err := peer.RepairNotificationSchedule(ctx, first); err != nil {
		t.Fatal(err)
	}
	retryAt := now.Add(time.Hour)
	if err := peer.Wait(ctx, &jobs[1], &DependencyWait{Reason: "paused", WorkID: "child", RecheckAt: retryAt}); err != nil {
		t.Fatal(err)
	}
	for i := 2; i < 32; i++ {
		finishScheduledNotification(t, q, &scan, now, jobs[i].ID)
	}
	if store.scheduleScans != 1 {
		t.Fatalf("consuming cached page used %d scans, want 1", store.scheduleScans)
	}
	finishScheduledNotification(t, q, &scan, now, first.ID)
	if store.scheduleScans != 2 {
		t.Fatalf("earlier insert was not found on the second scan: %d", store.scheduleScans)
	}
	for _, job := range jobs[32:] {
		finishScheduledNotification(t, q, &scan, now, job.ID)
	}

	// A restarted leader starts from durable data, including the retry deadline.
	var restarted NotificationScan
	if job, due, err := peer.NextNotification(ctx, retryAt.Add(-time.Nanosecond), &restarted); err != nil || job.ID != "" || !due.Equal(retryAt) {
		t.Fatalf("reopened scan selected %q before deadline %s: %v", job.ID, due, err)
	}
	job, due, err := peer.NextNotification(ctx, retryAt, &restarted)
	if err != nil || !due.IsZero() || job.ID != jobs[1].ID {
		t.Fatalf("reopened scan at deadline selected %q with due %s: %v", job.ID, due, err)
	}
	if _, err := peer.Claim(ctx, job); !errors.Is(err, storage.ErrConditionFailed) {
		t.Fatalf("claim ignored actual retry deadline: %v", err)
	}
}

func finishScheduledNotification(t *testing.T, q Queue, scan *NotificationScan, now time.Time, id string) {
	t.Helper()
	ctx := t.Context()
	job, _, err := q.NextNotification(ctx, now, scan)
	if err != nil || job.ID != id {
		t.Fatalf("scheduled job = %q, %v, want %q", job.ID, err, id)
	}
	claimed, err := q.Claim(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Finish(ctx, &claimed, nil, true, nil); err != nil {
		t.Fatal(err)
	}
	scan.RevisitHead()
}
