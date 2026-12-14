package app

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
)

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
