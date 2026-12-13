package app

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"registry-hub/internal/workqueue"
)

func TestNotificationBatchPersistsBoundedProgressAndSupersedesOldRevision(t *testing.T) {
	ctx := context.Background()
	s, manager, records := newTerminalDemandFixture(t)
	intent := newReadyBlobIntent(t, ctx, manager, records)
	for i := 1; i <= 20; i++ {
		if err := records.LinkBlobDemand(ctx, intent.ID, fmt.Sprintf("%032x", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.deferBlobNotification(ctx, intent.ID, ""); err != nil {
		t.Fatal(err)
	}
	q := s.backgroundQueue()
	job, _, err := q.NextNotification(ctx, time.Now(), &workqueue.NotificationScan{})
	if err != nil || job.ID == "" {
		t.Fatalf("schedule = %s, %v", job.ID, err)
	}
	job, err = q.Claim(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	progress, done, err := s.notificationBatch(ctx, &job)
	p := progress.(notificationProgress)
	if err != nil || done || p.Phase != 0 || p.Cursor.Entities < 2 || p.Cursor.Entities > 16 {
		t.Fatalf("batch = %#v, done = %v, err = %v", p, done, err)
	}
	// Replaying the same uncheckpointed batch must reuse the deterministic wake jobs.
	replayed, done, err := s.notificationBatch(ctx, &job)
	if err != nil || done || replayed.(notificationProgress).Cursor.Entities < 2 {
		t.Fatalf("replayed batch = %#v, done = %v, err = %v", replayed, done, err)
	}
	if err := s.finishBackgroundJob(ctx, q, &job, p, false, nil); err != nil {
		t.Fatal(err)
	}
	job, err = (workqueue.Queue{Store: s.store}).Read(ctx, "notify", job.ID)
	if err != nil {
		t.Fatal(err)
	}
	var resumed notificationProgress
	if err := json.Unmarshal(job.Progress, &resumed); err != nil || resumed.Cursor.Entities != p.Cursor.Entities || job.Fence != 1 {
		t.Fatalf("durable batch checkpoint = %#v, fence = %d, err = %v", resumed, job.Fence, err)
	}
	if err := records.LinkBlobDemand(ctx, intent.ID, fmt.Sprintf("%032x", 21)); err != nil {
		t.Fatal(err)
	}
	job, err = q.Claim(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	p.Phase = 4
	job.Progress, _ = json.Marshal(p)
	_, done, err = s.notificationBatch(ctx, &job)
	current, readErr := records.GetBlobIntent(ctx, intent.ID)
	if err != nil || readErr != nil || !done || !job.Superseded || current.WakeAcknowledged {
		t.Fatalf("old revision outcome = %v/%v, done = %v, superseded = %v, acknowledged = %v", err, readErr, done, job.Superseded, current.WakeAcknowledged)
	}
}
