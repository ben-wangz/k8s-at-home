package workqueue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
	job, at, err := q.NextNotification(context.Background(), now, &NotificationScan{})
	if err != nil || !at.IsZero() || job.ID != want {
		t.Fatalf("NextNotification = %q (%s), %v, want %q", job.ID, at, err, want)
	}
}

func TestNotificationScheduleClearsMoreThanOneFilesystemPage(t *testing.T) {
	ctx := context.Background()
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	q := Queue{Store: store}
	for i := 1; i <= 40; i++ {
		key := fmt.Sprintf("%s%020d/%s/%s", notificationSchedulePrefix, i, ID("gone"), ID("version"))
		if err := q.putNotificationSchedule(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	job, err := q.Enqueue(ctx, "notify", "healthy", "source", now)
	if err != nil {
		t.Fatal(err)
	}
	assertNextNotification(t, q, job.RunnableAt, job.ID)
	entries, err := storage.ScanAfter(ctx, store, notificationSchedulePrefix, "", 100)
	if err != nil || len(entries) != 1 || entries[0].Key != job.notificationScheduleKey() {
		t.Fatalf("expected only the current entry, got %d entries: %v", len(entries), err)
	}
}

type notificationReadFaultStore struct {
	*filesystem.Store
	badKey   string
	failList bool
}

func (s *notificationReadFaultStore) Get(ctx context.Context, key string) (storage.Object, error) {
	if key == s.badKey {
		return storage.Object{}, storage.ErrUnavailable
	}
	return s.Store.Get(ctx, key)
}

func (s *notificationReadFaultStore) ListAfter(ctx context.Context, prefix, after string, limit int) ([]storage.Entry, error) {
	if s.failList {
		return nil, storage.ErrUnavailable
	}
	return s.Store.ListAfter(ctx, prefix, after, limit)
}

func TestNotificationScheduleSkipsAndRechecksUnreadableJob(t *testing.T) {
	ctx := context.Background()
	base, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	store := &notificationReadFaultStore{Store: base}
	q := Queue{Store: store}
	now := time.Now().UTC()
	bad := seedLegacyNotification(t, q, "unreadable", time.Unix(0, 1).UTC())
	if err := q.RepairNotificationSchedule(ctx, bad); err != nil {
		t.Fatal(err)
	}
	for i := 2; i <= 129; i++ {
		key := fmt.Sprintf("%s%020d/%s/%s", notificationSchedulePrefix, i, bad.ID, strings.Repeat("a", 64))
		if err := q.putNotificationSchedule(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	good, err := q.Enqueue(ctx, "notify", "healthy", "source", now)
	if err != nil {
		t.Fatal(err)
	}
	now = good.RunnableAt
	store.badKey = Key("notify", bad.ID)
	var scan NotificationScan
	job, _, err := q.NextNotification(ctx, now.Add(time.Second), &scan)
	if err != nil || job.ID != "" || !scan.More() || !errors.Is(scan.SkippedErr, storage.ErrUnavailable) || scan.SkippedKey != bad.notificationScheduleKey() {
		t.Fatalf("first bounded scan did not preserve its continuation and report the fault: %q %+v %v", job.ID, scan, err)
	}
	job, _, err = q.NextNotification(ctx, now.Add(time.Second), &scan)
	if err != nil || job.ID != good.ID || scan.More() {
		t.Fatalf("continued scan did not find healthy work: %q %+v %v", job.ID, scan, err)
	}
	if _, err := base.Head(ctx, bad.notificationScheduleKey()); err != nil {
		t.Fatalf("faulted entry was removed: %v", err)
	}
	store.badKey = ""
	assertNextNotification(t, q, now.Add(time.Second), bad.ID)
	store.failList = true
	if _, _, err = q.NextNotification(ctx, now, &scan); !errors.Is(err, storage.ErrUnavailable) {
		t.Fatalf("global scan fault was not returned: %v", err)
	}
}
