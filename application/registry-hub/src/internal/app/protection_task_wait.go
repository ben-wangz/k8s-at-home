package app

import (
	"context"
	"errors"
	"registry-hub/internal/storage"
	"registry-hub/internal/tasks"
	"strings"
	"sync"
	"time"
)

const (
	maxProtectionTaskWaits = 256
	protectionWaitBatch    = 8
	protectionWaitInterval = 5 * time.Second
)

// Persisted task reconciliation covers restarts and waits beyond this local limit.
type protectionTaskWaits struct {
	mu      sync.Mutex
	pending map[string]time.Time
}

func (w *protectionTaskWaits) add(id string, due time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if previous, exists := w.pending[id]; exists {
		if due.Before(previous) {
			w.pending[id] = due
		}
		return
	}
	if len(w.pending) >= maxProtectionTaskWaits {
		return
	}
	if w.pending == nil {
		w.pending = make(map[string]time.Time)
	}
	w.pending[id] = due
}

func (w *protectionTaskWaits) due(now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, due := range w.pending {
		if !due.After(now) {
			return true
		}
	}
	return false
}

func (w *protectionTaskWaits) takeDue(now time.Time) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var id string
	var oldest time.Time
	for candidate, due := range w.pending {
		if !due.After(now) && (id == "" || due.Before(oldest)) {
			id, oldest = candidate, due
		}
	}
	delete(w.pending, id)
	return id
}

func isProtectionTaskWait(task tasks.Task) bool {
	if task.Status != tasks.WaitingDeps || task.CancelRequested || !strings.HasPrefix(task.WaitResourceKey, "protection/") {
		return false
	}
	switch task.WaitReason {
	case "protection_busy", "protection_reconcile_pending", "protection_write_pending":
		return true
	}
	return false
}

func (s *Service) canReconcileProtectionWaits() bool {
	return s.gate != nil && s.gate.State().State == "open" && !s.recoveryBlocked()
}

func (s *Service) reconcileQueuedProtectionWaits(ctx context.Context, now time.Time) {
	for count := 0; count < protectionWaitBatch && sourceBudgetAvailable(ctx) && s.canReconcileProtectionWaits(); count++ {
		id := s.protectionTaskWaits.takeDue(now)
		if id == "" {
			return
		}
		retry, err := s.reconcileProtectionTaskWait(ctx, id)
		if retry || err != nil {
			s.protectionTaskWaits.add(id, now.Add(protectionWaitInterval))
		}
		if err != nil && ctx.Err() == nil && !pureRecoveryPause(err) {
			s.backgroundEvent("task_reconciliation", "protection_wait_deferred", err)
		}
	}
}

func (s *Service) reconcileProtectionTaskWait(ctx context.Context, id string) (bool, error) {
	epoch := s.gate.State().Epoch
	task, err := s.tasks.Get(ctx, id)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil || !isProtectionTaskWait(task) {
		return false, err
	}
	ready, err := s.protectionTaskWaitReady(ctx, task)
	if err != nil || !ready || !s.canReconcileProtectionWaits() || s.gate.State().Epoch != epoch {
		return true, err
	}
	return false, s.wakeReconciledTask(ctx, task)
}

func (s *Service) protectionTaskWaitReady(ctx context.Context, task tasks.Task) (bool, error) {
	if !isProtectionTaskWait(task) {
		return false, nil
	}
	sessionID := strings.TrimPrefix(task.WaitResourceKey, "protection/")
	session, active, err := s.gate.protectionSession(ctx, sessionID)
	return err == nil && (!active || session.PendingOperations == 0 && session.RemoteWritePermit == "" && !session.UncertainRemoteResult && session.RemoteWrite == nil), err
}
