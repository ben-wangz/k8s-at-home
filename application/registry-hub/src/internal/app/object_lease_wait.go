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
	if err != nil {
		return err
	}
	if active {
		s.recordObjectLeaseWakeEntry(ctx, "deferred")
		return nil
	}
	exit, err := s.gate.Enter(ctx)
	if errors.Is(err, ErrWritesClosed) || errors.Is(err, ErrRecoveryBarrier) {
		s.recordObjectLeaseWakeEntry(ctx, "deferred")
		return nil
	}
	if err != nil {
		return err
	}
	defer exit()
	if err := inventory.ValidateWriteGuard(ctx); err != nil {
		return err
	}
	_, err = s.tasks.WakeMatchingObserved(ctx, task, func() { s.recordObjectLeaseWakeEntry(ctx, "transitioned") })
	if errors.Is(err, storage.ErrConditionFailed) || errors.Is(err, storage.ErrNotFound) {
		s.recordObjectLeaseWakeEntry(ctx, "stale")
	} else if err != nil {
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
		return s.removeStaleObjectLeaseWait(ctx, key, version)
	}
	return s.wakeObjectLeaseWaiter(ctx, task, key, version)
}

func (s *Service) removeStaleObjectLeaseWait(ctx context.Context, key, version string) error {
	s.recordObjectLeaseWakeEntry(ctx, "stale")
	if s.recoveryBlocked() || s.gate == nil {
		return nil
	}
	exit, err := s.gate.Enter(ctx)
	if errors.Is(err, ErrWritesClosed) || errors.Is(err, ErrRecoveryBarrier) {
		s.recordObjectLeaseWakeEntry(ctx, "deferred")
		return nil
	}
	if err != nil {
		return err
	}
	defer exit()
	if err := inventory.ValidateWriteGuard(ctx); err != nil {
		return err
	}
	return s.removeObjectLeaseWait(ctx, key, version)
}
