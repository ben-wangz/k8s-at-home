package app

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func TestNotificationRepairRoundEndsAtTraversal(t *testing.T) {
	for _, mode := range []string{"lookup_failure", "handler", "leader_exit"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) { testNotificationRepairRoundEndsAtTraversal(t, dir, mode) })
		})
	}
}

func testNotificationRepairRoundEndsAtTraversal(t *testing.T, dir, mode string) {
	t.Helper()
	s, q, holder := notificationLeaderFixture(t, dir)
	s.metrics = newMetrics()
	count := 1
	if mode == "leader_exit" {
		count = 33
	}
	for i := range count {
		if _, err := q.Enqueue(t.Context(), "notify", fmt.Sprint(i), "payload", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	inHandler := make(chan struct{}, 1)
	finish := make(chan struct{})
	lookupFailed := make(chan struct{}, 1)
	if mode == "lookup_failure" {
		s.store = failingRunnableLookup{Store: s.store, attempted: lookupFailed}
	}
	calls := 0
	stop := startNotificationTestLeader(t, s, holder, func(ctx context.Context, _ *workqueue.Job) (any, bool, error) {
		calls++
		if mode == "leader_exit" && calls == 1 {
			return nil, true, nil
		}
		inHandler <- struct{}{}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-finish:
			return nil, true, nil
		}
	})
	defer stop()
	watch := inHandler
	if mode == "lookup_failure" {
		watch = lookupFailed
	}
	select {
	case <-watch:
	case <-time.After(time.Second):
		t.Fatal("notification leader missed the expected boundary")
	}
	synctest.Wait()
	if mode == "handler" {
		p := s.metrics.backgroundProgress
		if histogramSamples(t, p.repairDuration, "complete") != 0 || metricValue(t, p.repairStarted).GetGauge().GetValue() != 0 {
			t.Fatal("repair started before the selected job finished")
		}
		time.Sleep(time.Second)
		close(finish)
		synctest.Wait()
		duration := metricValue(t, p.repairDuration.WithLabelValues("complete").(prometheus.Histogram)).GetHistogram().GetSampleSum()
		if duration >= 1 {
			t.Fatalf("repair duration %fs included handler time", duration)
		}
	}
	p := s.metrics.backgroundProgress
	if mode == "leader_exit" {
		if metricValue(t, p.repairStarted).GetGauge().GetValue() == 0 {
			t.Fatal("multi-page traversal was not recorded as open")
		}
		stop()
		if got := histogramSamples(t, p.repairDuration, "aborted"); got != 1 {
			t.Fatalf("aborted rounds = %d, want 1", got)
		}
	} else {
		if got := histogramSamples(t, p.repairDuration, "complete"); got != 1 {
			t.Fatalf("complete rounds = %d, want 1 after lookup and any handler", got)
		}
	}
	if metricValue(t, p.repairStarted).GetGauge().GetValue() != 0 || histogramSamples(t, p.repairDuration, "failed") != 0 {
		t.Fatal("completed or aborted traversal still reported active or failed")
	}
}

func TestNotificationRepairRoundAggregatesOnlyRepairFailures(t *testing.T) {
	p := newMetrics()
	var r notificationRepairRound
	r.start(p)
	r.page(p, false, storage.ErrUnavailable)
	r.start(p)
	r.page(p, true, nil)
	r.abort(p)
	if got := histogramSamples(t, p.backgroundProgress.repairDuration, "failed"); got != 1 {
		t.Fatalf("failed rounds = %d, want 1", got)
	}
	if got := histogramSamples(t, p.backgroundProgress.repairDuration, "aborted"); got != 0 {
		t.Fatalf("finished round also reported aborted = %d", got)
	}
}

type failingRunnableLookup struct {
	storage.Store
	attempted chan<- struct{}
}

func (s failingRunnableLookup) List(ctx context.Context, prefix, token string, limit int) ([]storage.Entry, string, error) {
	if prefix == workqueue.Prefix+"runnable/notify/" {
		select {
		case s.attempted <- struct{}{}:
		default:
		}
		return nil, "", storage.ErrUnavailable
	}
	return s.Store.List(ctx, prefix, token, limit)
}

func TestInventoryCheckpointMetricsIncludeTakeover(t *testing.T) {
	s, manager, _ := newTerminalDemandFixture(t)
	s.metrics = newMetrics()
	s.store = newObservedStore(s.store, s.metrics, nil)
	ctx := t.Context()
	leader, err := manager.Leases().Acquire(ctx, "inventory/builder", "test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	state := inventoryCheckpoint{BuildPhase: 4}
	if err := s.saveInventoryCheckpoint(ctx, &state); err != nil {
		t.Fatal(err)
	}
	p := s.metrics.backgroundProgress
	phase := "phase_4"
	before := wakeMetricCount(t, p.checkpointBytes.WithLabelValues(phase))
	if before <= 0 {
		t.Fatal("save did not record checkpoint bytes")
	}
	if err := s.claimInventory(ctx, leader, &state); err != nil {
		t.Fatal(err)
	}
	if after := wakeMetricCount(t, p.checkpointBytes.WithLabelValues(phase)); after <= before {
		t.Fatalf("takeover phase bytes = %g, before = %g", after, before)
	}
	if got := histogramSamples(t, p.checkpointDuration, phase, "success"); got != 2 {
		t.Fatalf("outer checkpoint updates = %d, want 2", got)
	}
}

func TestLeaseLifecycleMetricsPreserveWorkerAndTimeoutScope(t *testing.T) {
	for _, mode := range []string{"ordinary", "admitted", "external_deadline"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) { testLeaseLifecycleMetrics(t, dir, mode) })
		})
	}
}

func testLeaseLifecycleMetrics(t *testing.T, dir, mode string) {
	t.Helper()
	s, q, _ := notificationLeaderFixture(t, dir)
	s.metrics = newMetrics()
	const kind = "diagnostic_source_events"
	var acquireScope string
	observed := newObservedStore(leaseScopeStore{Store: q.Store, inspect: func(ctx context.Context) {
		if lease.StoragePurpose(ctx) == "lease_acquisition" {
			identity, _ := ctx.Value(diagnosticContextKey{}).(backgroundDiagnosticContext)
			acquireScope = identity.Scope
		}
	}}, s.metrics, nil)
	manager := lease.NewManager(observed)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if mode == "external_deadline" {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, 2*time.Second)
		defer stop()
	}
	acquire := s.acquireBackgroundUnitLease
	wantScope := "lease_acquisition"
	if mode == "ordinary" {
		acquire, wantScope = s.acquireBackgroundLease, "execution"
	} else if mode == "external_deadline" {
		wantScope = "external_deadline"
	}
	_, holder, release, err := acquire(ctx, kind, manager, "metrics-test", "owner", 900*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if acquireScope != wantScope {
		t.Fatalf("acquire diagnostic scope = %s, want %s", acquireScope, wantScope)
	}
	synctest.Wait()
	time.Sleep(350 * time.Millisecond)
	synctest.Wait()
	if err := release(); err != nil {
		t.Fatal(err)
	}
	cleanup := context.WithValue(ctx, diagnosticContextKey{}, backgroundDiagnosticContext{Kind: kind, Scope: "external_deadline"})
	if _, err := manager.DeleteReleased(cleanup, holder); err != nil {
		t.Fatal(err)
	}
	for purpose, operation := range map[string]string{"lease_acquisition": "put", "lease_renewal": "put", "lease_release": "put", "lease_cleanup": "delete_if_match"} {
		counter := s.metrics.storageWorkOps.WithLabelValues(kind, purpose, operation, "lease", "unspecified", "success")
		if n := wakeMetricCount(t, counter); n != 1 {
			t.Errorf("%s writes = %g, want 1", purpose, n)
		}
	}
	if _, purpose := storageWorkLabels(cleanup); purpose != "work" {
		t.Fatalf("lease purpose escaped operation: %s", purpose)
	}
}

type leaseScopeStore struct {
	storage.Store
	inspect func(context.Context)
}

func (s leaseScopeStore) Get(ctx context.Context, key string) (storage.Object, error) {
	s.inspect(ctx)
	return s.Store.Get(ctx, key)
}

func histogramSamples(t *testing.T, vector *prometheus.HistogramVec, labels ...string) uint64 {
	t.Helper()
	return metricValue(t, vector.WithLabelValues(labels...).(prometheus.Histogram)).GetHistogram().GetSampleCount()
}

func metricValue(t *testing.T, metric prometheus.Metric) *dto.Metric {
	t.Helper()
	var value dto.Metric
	if err := metric.Write(&value); err != nil {
		t.Fatal(err)
	}
	return &value
}
