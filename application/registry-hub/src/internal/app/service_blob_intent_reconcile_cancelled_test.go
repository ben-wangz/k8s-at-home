package app

import (
	"context"
	"errors"
	"registry-hub/internal/storage"
	"registry-hub/internal/tasks"
	"strings"
	"testing"
	"time"
)

func TestBlobIntentReconciliationDoesNotRestoreCancelledProtectionOwner(t *testing.T) {
	ctx := context.Background()
	service, manager, records := newTerminalDemandFixture(t)
	identity := tasks.BlobIdentity{
		Authority: "ghcr.io", Repository: "team/image", Digest: "sha256:" + strings.Repeat("8", 64),
	}
	intent, _, err := records.EnsureBlobIntent(ctx, identity, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	intent, err = records.SetBlobIntentReady(ctx, intent.ID, "application/octet-stream", "cache-v1", 2)
	if err != nil {
		t.Fatal(err)
	}
	sessionID := mustGateTestID(t)
	if err := service.gate.AdmitProtection(ctx, sessionID, "blob:"+identity.Digest, intent.ID, intent.ActualSize, 2, 1024); err != nil {
		t.Fatal(err)
	}
	if err := records.SetBlobIntentProtectionSession(ctx, intent.ID, sessionID); err != nil {
		t.Fatal(err)
	}
	intent, err = records.GetBlobIntent(ctx, intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	task, created, err := service.enqueueBlobIntent(ctx, intent)
	if err != nil || !created || task.ID != intent.ID {
		t.Fatalf("enqueue protected blob task = %#v created=%t error=%v", task, created, err)
	}
	if _, err := manager.Cancel(ctx, task.ID); err != nil {
		t.Fatalf("cancel protected blob task: %v", err)
	}
	remaining, err := service.gate.RemoveProtectionOwner(ctx, sessionID, task.ID)
	if err != nil || remaining != 0 {
		t.Fatalf("terminal cleanup owner removal = %d, error=%v", remaining, err)
	}
	staleIntent, err := records.GetBlobIntent(ctx, intent.ID)
	if err != nil || staleIntent.State != tasks.IntentReady {
		t.Fatalf("fixture did not retain the pre-cleanup intent state: %#v error=%v", staleIntent, err)
	}
	if _, _, err := service.enqueueBlobIntent(ctx, staleIntent); !errors.Is(err, storage.ErrConditionFailed) {
		t.Fatalf("enqueue after cancellation = %v, want condition failure", err)
	}
	owners, err := service.gate.ProtectionSessionOwners(ctx, sessionID)
	if err != nil || len(owners) != 0 {
		t.Fatalf("cancelled blob task regained protection owners = %v, error=%v", owners, err)
	}
	drainBackgroundWork(t, service, "terminal_cleanup")
	if state := service.gate.State(); state.ProtectionSessionCount != 0 || state.ReservedDistributionBytes != 0 {
		t.Fatalf("terminal cleanup did not release the cancelled blob session: %#v", state)
	}
}
