package app

import (
	"context"
	"registry-hub/internal/tasks"
	"testing"
	"time"
)

func TestProtectionWaitResumesAfterSessionBecomesIdle(t *testing.T) {
	ctx := context.Background()
	f, task := quotaCoveredFixture(t)
	manager := f.service.tasks
	holder, err := manager.Leases().Acquire(ctx, "tasks/"+task.ID, "protection-wait-test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Leases().Release(ctx, holder)
	task.Status, task.WaitReason, task.WaitResourceKey = tasks.WaitingDeps, "protection_busy", "protection/"+task.ProtectionSessionID
	if err := manager.SaveProgress(ctx, &task, holder); err != nil {
		t.Fatal(err)
	}
	finish, err := f.service.gate.BeginProtectionOperation(ctx, task.ProtectionSessionID)
	if err != nil {
		t.Fatal(err)
	}
	processor := &solidifier{service: f.service, tasks: manager, gate: f.service.gate}
	processor.TaskYielded(ctx, &task)
	now := time.Now()
	f.service.reconcileQueuedProtectionWaits(ctx, now)
	current, err := manager.Get(ctx, task.ID)
	if err != nil || current.Status != tasks.WaitingDeps {
		t.Fatalf("busy session should keep the task waiting: %s, %v", current.Status, err)
	}
	if f.service.protectionTaskWaits.due(now) {
		t.Fatal("the busy task should wait before being checked again")
	}
	if err := finish(ctx); err != nil {
		t.Fatal(err)
	}
	f.service.reconcileQueuedProtectionWaits(ctx, now.Add(protectionWaitInterval))
	current, err = manager.Get(ctx, task.ID)
	if err != nil || current.Status != tasks.Pending || current.WaitResourceKey != "" {
		t.Fatalf("idle session should make the task runnable: %s, %q, %v", current.Status, current.WaitResourceKey, err)
	}
}
