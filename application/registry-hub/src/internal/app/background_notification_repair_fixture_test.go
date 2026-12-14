package app

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/scheduler"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
)

const notificationIndexPrefixForTest = workqueue.Prefix + "runnable/notify/"

func enqueueRepairTestJob(t *testing.T, q workqueue.Queue, source string) workqueue.Job {
	t.Helper()
	job, err := q.Enqueue(t.Context(), "notify", source, "payload", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func removeRepairTestIndex(t *testing.T, q workqueue.Queue, id string) {
	t.Helper()
	entries, err := storage.ScanAfter(t.Context(), q.Store, notificationIndexPrefixForTest, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Key, "/"+id+"/") {
			actual, err := q.Store.Head(t.Context(), entry.Key)
			if err != nil {
				t.Fatal(err)
			}
			if err := q.Store.DeleteIfMatch(t.Context(), entry.Key, actual.Version); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("no index entry for %s", id)
}

func assertNotifyPermitsReleased(t *testing.T, s *Service) {
	t.Helper()
	if status := s.backgroundScheduler.Status(scheduler.Ordinary); status.Running != 0 || status.Pending != 0 || status.Blocked != 0 {
		t.Fatalf("notify scheduler leaked a permit or waiter: %+v", status)
	}
}

func repairBudgetEvents(t *testing.T, s *Service, event string) float64 {
	t.Helper()
	return metricValue(t, s.metrics.backgroundProgress.repairEvents.WithLabelValues(event)).GetCounter().GetValue()
}

type repairBudgetTestStore struct {
	storage.Store
	scan               func(context.Context) error
	read               func(context.Context, string) error
	unknownIndexCommit bool
}

func (s *repairBudgetTestStore) List(ctx context.Context, prefix, token string, limit int) ([]storage.Entry, string, error) {
	if prefix == notificationJobPrefix && s.scan != nil {
		if err := s.scan(ctx); err != nil {
			return nil, "", err
		}
	}
	return s.Store.List(ctx, prefix, token, limit)
}

func (s *repairBudgetTestStore) ListAfter(ctx context.Context, prefix, after string, limit int) ([]storage.Entry, error) {
	return storage.ScanAfter(ctx, s.Store, prefix, after, limit)
}

func (s *repairBudgetTestStore) Get(ctx context.Context, key string) (storage.Object, error) {
	if s.read != nil && strings.HasPrefix(key, notificationJobPrefix) {
		if _, purpose := storageWorkLabels(ctx); purpose == "notify_repair" {
			if err := s.read(ctx, key); err != nil {
				return storage.Object{}, err
			}
		}
	}
	return s.Store.Get(ctx, key)
}

func (s *repairBudgetTestStore) Put(ctx context.Context, key string, body io.Reader, size int64, opts storage.PutOptions) (storage.Entry, error) {
	entry, err := s.Store.Put(ctx, key, body, size, opts)
	if err == nil && s.unknownIndexCommit && strings.HasPrefix(key, notificationIndexPrefixForTest) {
		s.unknownIndexCommit = false
		return storage.Entry{}, storage.ErrUnknownCommit
	}
	return entry, err
}
