package app

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"registry-hub/internal/diagnostics"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
)

func TestDiagnosticRetentionWriterLeaseRetryPostgres(t *testing.T) {
	dsn := os.Getenv("REGISTRY_HUB_TEST_DIAGNOSTIC_LEASE_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires a fresh isolated PostgreSQL diagnostic lease database")
	}
	scenario := os.Getenv("REGISTRY_HUB_TEST_DIAGNOSTIC_LEASE_SCENARIO")
	if scenario == "" {
		scenario = "preserves retry identity after HEAD failure"
	}
	switch scenario {
	case "preserves retry identity after HEAD failure", "protects newer released lease after HEAD", "archives failure before retry":
	default:
		t.Fatalf("unknown PostgreSQL diagnostic lease scenario %q", scenario)
	}
	base, err := dbstate.Open(t.Context(), "postgres", dsn, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = base.Close() })
	t.Run(scenario, func(t *testing.T) {
		if scenario == "archives failure before retry" {
			testDiagnosticWriterLeaseFailureArchive(t, base)
			return
		}
		testDiagnosticRetentionWriterLeaseRetry(t, base, scenario, true)
	})
}

func newDiagnosticWriterLeaseRetentionService(ctx context.Context, base storage.Store, logs *bytes.Buffer, id string) *Service {
	logger := slog.New(slog.NewTextHandler(logs, nil))
	metrics := newMetrics()
	store := newObservedStore(base, metrics, logger)
	s := &Service{ctx: ctx, store: store, metrics: metrics, logger: logger, instanceID: id, diagnosticEvents: make(chan diagnostics.Event, 8)}
	store.diagnosticFailure = s.recordDiagnosticStorageFailure
	return s
}

func assertDiagnosticWriterLeaseHeadRetry(t *testing.T, s *Service, fault *diagnosticRetentionLeaseDeleteStore, logs *bytes.Buffer, leader lease.Lease, kind string, p *sourceSweepCheckpoint, before storage.Entry, due time.Time, dispatch *sourceRetryDispatchState, postgres bool) {
	t.Helper()
	ctx := t.Context()
	fault.failHead = true
	started := time.Now()
	processed, err := s.dispatchScheduledSourceRetry(ctx, leader, kind, p, s.cleanupDiagnosticRetentionEntry, due, false, dispatch)
	fault.failHead = false
	if err != nil || processed || dispatch.backoff != 2*time.Second || dispatch.after.Before(started.Add(time.Second)) {
		t.Fatalf("failed HEAD did not apply dispatch backoff: processed=%t state=%+v err=%v", processed, dispatch, err)
	}
	if !postgres {
		if processed, err := s.dispatchScheduledSourceRetry(ctx, leader, kind, p, s.cleanupDiagnosticRetentionEntry, due, false, dispatch); err != nil || processed || fault.deletes != 1 {
			t.Fatalf("retry ran during dispatch backoff: processed=%t deletes=%d err=%v", processed, fault.deletes, err)
		}
	}
	entry, err := s.store.Head(ctx, before.Key)
	if err != nil || entry.Version != before.Version {
		t.Fatalf("HEAD failure changed pending retry identity: %q -> %q (err=%v)", before.Version, entry.Version, err)
	}
	counter := &dto.Metric{}
	if err := s.metrics.storageOps.WithLabelValues("head", "unavailable").Write(counter); err != nil || counter.GetCounter().GetValue() != 1 {
		t.Fatalf("failed HEAD metric=%v err=%v", counter, err)
	}
	if !bytes.Contains(logs.Bytes(), []byte(`msg="storage operation failed" operation=head error_class=unavailable`)) || !bytes.Contains(logs.Bytes(), []byte(`work_kind=`+kind+` event=retry_dispatch_failed error_class=unavailable`)) {
		t.Fatalf("missing failed HEAD or dispatch warning: %s", logs)
	}
}

func (s *diagnosticRetentionLeaseDeleteStore) ListMetadata(ctx context.Context, prefix, token string, limit int) ([]storage.Entry, string, error) {
	return storage.Scan(ctx, s.Store, prefix, token, limit)
}

type diagnosticRetentionLeaseDeleteStore struct {
	storage.Store
	key          string
	fail         bool
	deletes      int
	lastVersion  string
	deleteErr    error
	commitDelete bool
	beforeDelete func()
	failHead     bool
	afterHead    func()
}

func (s *diagnosticRetentionLeaseDeleteStore) DeleteIfMatch(ctx context.Context, key, version string) error {
	if key == s.key {
		s.deletes++
		s.lastVersion = version
		if s.fail {
			return storage.ErrUnavailable
		}
		if s.beforeDelete != nil {
			s.beforeDelete()
		}
		if s.deleteErr != nil {
			if s.commitDelete {
				if err := s.Store.DeleteIfMatch(ctx, key, version); err != nil {
					return err
				}
			}
			return s.deleteErr
		}
	}
	return s.Store.DeleteIfMatch(ctx, key, version)
}

func (s *diagnosticRetentionLeaseDeleteStore) Head(ctx context.Context, key string) (storage.Entry, error) {
	if key == s.key && s.failHead {
		return storage.Entry{}, storage.ErrUnavailable
	}
	entry, err := s.Store.Head(ctx, key)
	if key == s.key && s.afterHead != nil && err == nil {
		after := s.afterHead
		s.afterHead = nil
		after()
	}
	return entry, err
}
