package workqueue

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
)

func TestNotificationScheduleOrdersAndRepairsCurrentVersions(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := filesystem.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	q := Queue{Store: store}
	now := time.Now().UTC()
	old := seedLegacyNotification(t, q, "old", now.Add(-time.Hour))
	newer, err := q.Enqueue(ctx, "notify", "new", "source", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.RepairNotificationSchedule(ctx, old); err != nil {
		t.Fatal(err)
	}
	assertNextNotification(t, q, now.Add(time.Second), old.ID)
	claimed, err := q.Claim(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.RepairNotificationSchedule(ctx, old); err != nil { // A delayed repair can publish a stale candidate.
		t.Fatal(err)
	}
	reopened, err := filesystem.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	restarted := Queue{Store: reopened}
	assertNextNotification(t, restarted, now.Add(time.Second), newer.ID)
	if err := restarted.Finish(ctx, &claimed, "progress", false, nil); err != nil {
		t.Fatal(err)
	}
	assertNextNotification(t, restarted, now.Add(time.Second), newer.ID)
	newer, err = restarted.Claim(ctx, newer)
	if err != nil {
		t.Fatal(err)
	}
	assertNextNotification(t, restarted, now.Add(time.Second), old.ID)
	if err := restarted.Finish(ctx, &newer, nil, false, &DependencyWait{Reason: "dep", WorkID: "child", RecheckAt: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	assertNextNotification(t, restarted, now.Add(time.Second), old.ID)
	if err := restarted.ResumeDependency(ctx, &newer); err != nil {
		t.Fatal(err)
	}
	_, err = restarted.Claim(ctx, mustReadNotification(t, restarted, old.ID))
	if err != nil {
		t.Fatal(err)
	}
	assertNextNotification(t, restarted, now.Add(time.Second), newer.ID)
}

func mustReadNotification(t *testing.T, q Queue, id string) Job {
	t.Helper()
	job, err := q.Read(context.Background(), "notify", id)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func seedLegacyNotification(t *testing.T, q Queue, source string, at time.Time) Job {
	t.Helper()
	ctx := context.Background()
	id := ID("notify", source)
	job := Job{ID: id, Kind: "notify", State: "pending", SchemaVersion: 1, CreatedAt: at, EnqueuedAt: at, Payload: json.RawMessage(`"source"`)}
	data, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Store.Put(ctx, Key(job.Kind, id), bytes.NewReader(data), int64(len(data)), storage.PutOptions{IfAbsent: true}); err != nil {
		t.Fatal(err)
	}
	job, err = q.Read(ctx, job.Kind, id)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func assertNextNotification(t *testing.T, q Queue, now time.Time, want string) {
	t.Helper()
	job, at, err := q.NextNotification(context.Background(), now)
	if err != nil || !at.IsZero() || job.ID != want {
		t.Fatalf("NextNotification = %q (%s), %v, want %q", job.ID, at, err, want)
	}
}
