package workqueue

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
)

type countingNotificationStore struct {
	*filesystem.Store
	scheduleScans int
}

func (s *countingNotificationStore) ListAfter(ctx context.Context, prefix, after string, limit int) ([]storage.Entry, error) {
	if prefix == notificationSchedulePrefix {
		s.scheduleScans++
	}
	return s.Store.ListAfter(ctx, prefix, after, limit)
}

func BenchmarkNotificationScheduleDrain(b *testing.B) {
	const jobs = 320
	ctx := b.Context()
	var scans int
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		base, err := filesystem.New(b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		store := &countingNotificationStore{Store: base}
		q := Queue{Store: store}
		at := time.Now().Add(-time.Second).UTC()
		for j := 0; j < jobs; j++ {
			source := fmt.Sprintf("notify-benchmark-%d", j)
			if _, err := q.Enqueue(ctx, "notify", source, strings.Repeat("x", 32), at); err != nil {
				b.Fatal(err)
			}
		}
		b.StartTimer()
		var scan NotificationScan
		for j := 0; j < jobs; j++ {
			job, _, err := q.NextNotification(ctx, time.Now(), &scan)
			if err != nil || job.ID == "" {
				b.Fatalf("lookup %d: %q, %v", j, job.ID, err)
			}
			claimed, err := q.Claim(ctx, job)
			if err != nil {
				b.Fatal(err)
			}
			if err := q.Finish(ctx, &claimed, nil, true, nil); err != nil {
				b.Fatal(err)
			}
			scan.RevisitHead()
		}
		b.StopTimer()
		scans += store.scheduleScans
		if err := base.Close(); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(scans)/float64(b.N*jobs), "scans/job")
	b.ReportMetric(float64(b.N*jobs)/b.Elapsed().Seconds(), "jobs/s")
}
