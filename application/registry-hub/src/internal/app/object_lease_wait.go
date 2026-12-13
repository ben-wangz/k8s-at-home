package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"registry-hub/internal/tasks"
	"strconv"
	"strings"
	"time"
)

const objectLeaseWaitPrefix = "tasks/object-lease-waits/v1/"

type objectLeaseWait struct {
	Resource string `json:"resource"`
	TaskID   string `json:"taskID"`
}

func isObjectLeaseWait(task tasks.Task) bool {
	return task.Status == tasks.WaitingDeps && !task.CancelRequested && task.WaitReason == "object_lease_pending" && strings.HasPrefix(task.WaitResourceKey, "objects/")
}

func objectLeaseResourcePrefix(resource string) string {
	return objectLeaseWaitPrefix + inventory.ID(resource) + "/"
}

func objectLeaseWaitKey(task tasks.Task) string {
	return objectLeaseResourcePrefix(task.WaitResourceKey) + inventory.ID(task.ID, task.RoundID, task.AttemptID,
		strconv.FormatUint(task.Generation, 10), strconv.FormatUint(task.QuotaWakeRevision, 10), task.VerificationWorkID, task.ProtectionSessionID) + ".json"
}

func (s *Service) signalObjectLeaseRelease(resource string) {
	select {
	case s.objectLeaseWakes <- resource:
	default:
	}
}

func (s *Service) registerObjectLeaseWait(ctx context.Context, task tasks.Task) error {
	if !isObjectLeaseWait(task) || s.recoveryBlocked() {
		return nil
	}
	key := objectLeaseWaitKey(task)
	entry, err := s.store.Head(ctx, key)
	if errors.Is(err, storage.ErrNotFound) {
		data, encodeErr := json.Marshal(objectLeaseWait{Resource: task.WaitResourceKey, TaskID: task.ID})
		if encodeErr != nil {
			return encodeErr
		}
		if err := inventory.ValidateWriteGuard(ctx); err != nil {
			return err
		}
		entry, err = s.store.Put(ctx, key, bytes.NewReader(data), int64(len(data)), storage.PutOptions{IfAbsent: true})
		if errors.Is(err, storage.ErrAlreadyExists) || errors.Is(err, storage.ErrConditionFailed) || errors.Is(err, storage.ErrUnknownCommit) {
			entry, err = s.store.Head(ctx, key)
		}
	}
	if err != nil {
		return err
	}
	// Recheck after publishing the link to cover a release before registration.
	return s.wakeObjectLeaseWaiter(ctx, task, entry.Key, entry.Version)
}

func (s *Service) wakeObjectLeaseWaiter(ctx context.Context, task tasks.Task, key, version string) error {
	if s.recoveryBlocked() || s.gate == nil {
		return nil
	}
	active, err := s.tasks.Leases().Active(ctx, task.WaitResourceKey)
	if err != nil || active {
		return err
	}
	exit, err := s.gate.Enter(ctx)
	if errors.Is(err, ErrWritesClosed) || errors.Is(err, ErrRecoveryBarrier) {
		return nil
	}
	if err != nil {
		return err
	}
	defer exit()
	if err := inventory.ValidateWriteGuard(ctx); err != nil {
		return err
	}
	if err := s.wakeReconciledTask(ctx, task); err != nil {
		return err
	}
	return s.removeObjectLeaseWait(ctx, key, version)
}

func (s *Service) removeObjectLeaseWait(ctx context.Context, key, version string) error {
	if key == "" || version == "" {
		return storage.ErrConditionFailed
	}
	err := s.store.DeleteIfMatch(ctx, key, version)
	if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrConditionFailed) {
		return nil
	}
	return err
}

func (s *Service) pollObjectLeaseWait(ctx context.Context, key string) error {
	link, version, err := inventory.Read[objectLeaseWait](ctx, s.store, key)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	task, err := s.tasks.Get(ctx, link.TaskID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if !isObjectLeaseWait(task) || task.WaitResourceKey != link.Resource || key != objectLeaseWaitKey(task) {
		return s.removeObjectLeaseWait(ctx, key, version)
	}
	return s.wakeObjectLeaseWaiter(ctx, task, key, version)
}

func (s *Service) runObjectLeaseWakes(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	var after string
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case resource := <-s.objectLeaseWakes:
			s.pollObjectLeaseWakes(ctx, objectLeaseResourcePrefix(resource), "")
		case <-ticker.C:
			after = s.pollObjectLeaseWakes(ctx, objectLeaseWaitPrefix, after)
		}
	}
}

func (s *Service) pollObjectLeaseWakes(ctx context.Context, prefix, after string) string {
	if s.recoveryBlocked() {
		return after
	}
	unit, release, admitted := s.beginBackgroundUnit(ctx, "object_lease_wake", 2*time.Second)
	if !admitted {
		return after
	}
	defer release()
	entries, err := storage.ScanAfter(unit, s.store, prefix, after, 32)
	if err != nil {
		s.backgroundEvent("object_lease_wake", "scan_deferred", err)
		return after
	}
	for _, entry := range entries {
		if unit.Err() != nil {
			return after
		}
		after = entry.Key
		if err := s.pollObjectLeaseWait(unit, entry.Key); err != nil {
			s.backgroundEvent("object_lease_wake", "wake_deferred", err)
		}
	}
	if len(entries) < 32 {
		return ""
	}
	return after
}
