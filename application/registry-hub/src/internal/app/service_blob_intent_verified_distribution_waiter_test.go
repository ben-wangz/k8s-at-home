package app

import (
	"context"
	"testing"
	"time"

	"registry-hub/internal/tasks"
)

func TestVerifiedBlobYieldHandsOffDistributionQuota(t *testing.T) {
	const maxBytes = 1024
	for _, test := range []struct {
		name        string
		headBytes   int64
		queueSecond bool
		setGate     func(context.Context, *Service) error
		wantHead    tasks.State
	}{
		{name: "single root wakes", headBytes: 128, wantHead: tasks.Pending},
		{name: "only oldest root wakes", headBytes: 128, queueSecond: true, wantHead: tasks.Pending},
		{name: "oversized head keeps both roots parked", headBytes: maxBytes + 1, queueSecond: true, wantHead: tasks.WaitingQuota},
		{
			name: "closed gate keeps root parked", headBytes: 128, wantHead: tasks.WaitingQuota,
			setGate: func(ctx context.Context, service *Service) error { return service.gate.BeginDrain(ctx) },
		},
		{
			name: "recovery barrier keeps root parked", headBytes: 128, wantHead: tasks.WaitingQuota,
			setGate: func(ctx context.Context, service *Service) error {
				return service.gate.SetRecoveryBarrier(ctx, "quota_handoff_test")
			},
		},
		{
			name: "starting recovery keeps root parked", headBytes: 128, wantHead: tasks.WaitingQuota,
			setGate: func(_ context.Context, service *Service) error {
				service.recoveryStarting.Store(true)
				return nil
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			// This fixture starts neither task workers nor the periodic quota sweep.
			service, manager, records := newTerminalDemandFixture(t)
			service.cfg.Solidification.MaxProtectionSessions = 1
			service.cfg.Solidification.MaxUnanchoredDistributionBytes = maxBytes
			intent := newReadyBlobIntent(t, ctx, manager, records)
			blob, err := manager.Get(ctx, intent.ID)
			if err != nil {
				t.Fatal(err)
			}
			queuedAt := time.Now().UTC().Add(-time.Minute)
			blob.Status = tasks.Running
			blob.QuotaWaitAt, blob.QuotaWaitReason = queuedAt, "distribution_quota"
			saveDistributionHandoffTask(t, ctx, manager, &blob)

			head := parkDistributionHandoffRoot(t, ctx, manager, "head", queuedAt.Add(time.Second), test.headBytes)
			var second tasks.Task
			if test.queueSecond {
				second = parkDistributionHandoffRoot(t, ctx, manager, "second", queuedAt.Add(2*time.Second), 128)
			}
			if turn, err := manager.IsQuotaTurn(ctx, head.ID, head.WaitReason); err != nil || turn {
				t.Fatalf("root turn while blob holds predecessor slot = %t, %v; want false, nil", turn, err)
			}
			assertDistributionHandoffRoot(t, ctx, manager, head, tasks.WaitingQuota)

			if _, err := records.SetBlobIntentState(ctx, blob.ID, tasks.IntentVerified, "", ""); err != nil {
				t.Fatal(err)
			}
			blob.Status, blob.WaitReason = tasks.VerifiedLocal, "awaiting_manifest_anchor"
			blob.QuotaWaitAt, blob.QuotaWaitReason = time.Time{}, ""
			saveDistributionHandoffTask(t, ctx, manager, &blob)
			assertDistributionHandoffRoot(t, ctx, manager, head, tasks.WaitingQuota)
			if test.setGate != nil {
				if err := test.setGate(ctx, service); err != nil {
					t.Fatal(err)
				}
			}
			processor := &solidifier{service: service, tasks: manager, gate: service.gate}
			processor.TaskYielded(ctx, &blob)

			assertDistributionHandoffRoot(t, ctx, manager, head, test.wantHead)
			if test.queueSecond {
				assertDistributionHandoffRoot(t, ctx, manager, second, tasks.WaitingQuota)
			}
		})
	}
}

func parkDistributionHandoffRoot(t *testing.T, ctx context.Context, manager *tasks.Manager, suffix string, queuedAt time.Time, bytes int64) tasks.Task {
	t.Helper()
	root := newDemandRootTask(t, ctx, manager, suffix)
	root.Status, root.WaitReason = tasks.WaitingQuota, "distribution_quota"
	root.QuotaWaitAt, root.QuotaWaitReason = queuedAt, root.WaitReason
	root.QuotaWaitBytes = bytes
	saveDistributionHandoffTask(t, ctx, manager, &root)
	return root
}

func saveDistributionHandoffTask(t *testing.T, ctx context.Context, manager *tasks.Manager, task *tasks.Task) {
	t.Helper()
	currentLease, err := manager.Leases().Acquire(ctx, "tasks/"+task.ID, "distribution-handoff-test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := manager.Leases().Release(ctx, currentLease); err != nil {
			t.Error(err)
		}
	}()
	if err := manager.SaveProgress(ctx, task, currentLease); err != nil {
		t.Fatal(err)
	}
}

func assertDistributionHandoffRoot(t *testing.T, ctx context.Context, manager *tasks.Manager, root tasks.Task, wantStatus tasks.State) {
	t.Helper()
	persisted, err := manager.Get(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantWaitReason := root.WaitReason
	if wantStatus == tasks.Pending {
		wantWaitReason = ""
	}
	if persisted.Status != wantStatus || persisted.WaitReason != wantWaitReason {
		t.Fatalf("root %s state = %s / %q; want %s / %q", root.Reference, persisted.Status, persisted.WaitReason, wantStatus, wantWaitReason)
	}
	if !persisted.QuotaWaitAt.Equal(root.QuotaWaitAt) || persisted.QuotaWaitReason != root.QuotaWaitReason {
		t.Fatalf("root %s FIFO position = %s / %q; want %s / %q", root.Reference, persisted.QuotaWaitAt, persisted.QuotaWaitReason, root.QuotaWaitAt, root.QuotaWaitReason)
	}
}
