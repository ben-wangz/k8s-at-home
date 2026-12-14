package workqueue

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
)

type countingNotificationStore struct {
	*filesystem.Store
	scheduleScans int
	schedulePuts  int
	scheduleDrops int
	scheduleHeads int
	writes        int
}

func (s *countingNotificationStore) ListAfter(ctx context.Context, prefix, after string, limit int) ([]storage.Entry, error) {
	if prefix == notificationSchedulePrefix {
		s.scheduleScans++
	}
	return s.Store.ListAfter(ctx, prefix, after, limit)
}

func (s *countingNotificationStore) Put(ctx context.Context, key string, body io.Reader, size int64, options storage.PutOptions) (storage.Entry, error) {
	s.writes++
	if strings.HasPrefix(key, notificationSchedulePrefix) {
		s.schedulePuts++
	}
	return s.Store.Put(ctx, key, body, size, options)
}

func (s *countingNotificationStore) Head(ctx context.Context, key string) (storage.Entry, error) {
	if strings.HasPrefix(key, notificationSchedulePrefix) {
		s.scheduleHeads++
	}
	return s.Store.Head(ctx, key)
}

func (s *countingNotificationStore) DeleteIfMatch(ctx context.Context, key, version string) error {
	s.writes++
	if strings.HasPrefix(key, notificationSchedulePrefix) {
		s.scheduleDrops++
	}
	return s.Store.DeleteIfMatch(ctx, key, version)
}

func TestNotificationScheduleTerminalDrainOnlyDeletesIndex(t *testing.T) {
	const jobs = 40
	ctx := t.Context()
	base, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	q := Queue{Store: base}
	for i := range jobs {
		if _, err := q.Enqueue(ctx, "notify", fmt.Sprintf("terminal-%d", i), nil, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	store := &countingNotificationStore{Store: base}
	q.Store = store
	if err := drainNotificationSchedule(ctx, q, jobs); err != nil {
		t.Fatal(err)
	}
	t.Logf("completed=%d scans=%d index puts=%d deletes=%d heads=%d writes=%d", jobs, store.scheduleScans, store.schedulePuts, store.scheduleDrops, store.scheduleHeads, store.writes)
	if store.schedulePuts != 0 || store.scheduleDrops != jobs || store.scheduleHeads > jobs || store.writes != 5*jobs {
		t.Fatal("terminal drain must only delete the current index")
	}
}

func BenchmarkNotificationScheduleDrain(b *testing.B) {
	const jobs = 320
	ctx := b.Context()
	var scans, puts, drops, heads, writes int
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		base, err := filesystem.New(b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		q := Queue{Store: base}
		at := time.Now().Add(-time.Second).UTC()
		for j := 0; j < jobs; j++ {
			source := fmt.Sprintf("notify-benchmark-%d", j)
			if _, err := q.Enqueue(ctx, "notify", source, strings.Repeat("x", 32), at); err != nil {
				b.Fatal(err)
			}
		}
		store := &countingNotificationStore{Store: base}
		q.Store = store
		b.StartTimer()
		if err := drainNotificationSchedule(ctx, q, jobs); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		scans += store.scheduleScans
		puts += store.schedulePuts
		drops += store.scheduleDrops
		heads += store.scheduleHeads
		writes += store.writes
		if err := base.Close(); err != nil {
			b.Fatal(err)
		}
	}
	completed := float64(b.N * jobs)
	b.ReportMetric(float64(scans)/completed, "scans/job")
	b.ReportMetric(float64(puts)/completed, "index_put/job")
	b.ReportMetric(float64(drops)/completed, "index_delete/job")
	b.ReportMetric(float64(heads)/completed, "index_head/job")
	b.ReportMetric(float64(writes)/completed, "writes/job")
	b.ReportMetric(completed/b.Elapsed().Seconds(), "jobs/s")
}

func drainNotificationSchedule(ctx context.Context, q Queue, jobs int) error {
	var scan NotificationScan
	for j := range jobs {
		job, _, err := q.NextNotification(ctx, time.Now(), &scan)
		if err != nil || job.ID == "" {
			return fmt.Errorf("lookup %d: job %q, error %v", j, job.ID, err)
		}
		claimed, err := q.Claim(ctx, job)
		if err != nil {
			return err
		}
		if err := q.Finish(ctx, &claimed, nil, true, nil); err != nil {
			return err
		}
		scan.RevisitHead()
	}
	return nil
}
