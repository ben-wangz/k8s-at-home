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

func TestNotificationScheduleSkipsLiveClaimsAcrossPages(t *testing.T) {
	ctx := t.Context()
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	q := Queue{Store: store}
	start := time.Now().UTC().Add(-time.Hour)
	var first, earliest Job
	for i := range 129 {
		job := seedLegacyNotification(t, q, fmt.Sprintf("claimed-%d", i), start.Add(time.Duration(i)*time.Second))
		if err := q.RepairNotificationSchedule(ctx, job); err != nil {
			t.Fatal(err)
		}
		duration := 10 * time.Minute
		if i == 0 {
			duration = 2 * time.Minute
		} else if i == 128 {
			duration = time.Minute
		}
		claimed, err := q.ClaimFor(ctx, job, duration)
		if err != nil || claimed.scheduleKey != job.scheduleKey {
			t.Fatalf("claim %d did not retain its index: %v", i, err)
		}
		if i == 0 {
			first = claimed
		} else if i == 128 {
			earliest = claimed
		}
	}
	healthy, err := q.Enqueue(ctx, "notify", "healthy-behind-live-claims", nil, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	var scan NotificationScan
	if job, _, err := q.NextNotification(ctx, now, &scan); err != nil || job.ID != "" || !scan.More() {
		t.Fatalf("bounded scan did not continue beyond the first four pages: %q %v", job.ID, err)
	}
	finishScheduledNotification(t, q, &scan, now, healthy.ID)
	if _, err := q.Store.Head(ctx, first.scheduleKey); err != nil {
		t.Fatalf("live index was removed: %v", err)
	}
	if job, _, err := q.NextNotification(ctx, now, &scan); err != nil || job.ID != "" || !scan.More() {
		t.Fatalf("incomplete idle scan lost continuation: %q %v", job.ID, err)
	}
	if job, due, err := q.NextNotification(ctx, now, &scan); err != nil || job.ID != "" || scan.More() || !due.Equal(earliest.LeaseUntil) {
		t.Fatalf("idle scan returned %q due %v, want earliest lease %v: %v", job.ID, due, earliest.LeaseUntil, err)
	}
	if job, _, err := q.NextNotification(ctx, earliest.LeaseUntil, &scan); err != nil || job.ID != "" || !scan.More() {
		t.Fatalf("scan at lease deadline lost continuation: %q %v", job.ID, err)
	}
	if job, _, err := q.NextNotification(ctx, earliest.LeaseUntil, &scan); err != nil || job.ID != earliest.ID {
		t.Fatalf("scan at lease deadline selected %q, want %q: %v", job.ID, earliest.ID, err)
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
