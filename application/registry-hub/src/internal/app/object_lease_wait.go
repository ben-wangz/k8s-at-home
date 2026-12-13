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
	s.runObjectLeaseWakeLoop(ctx, 5*time.Second, s.pollObjectLeaseWakes)
}

type objectLeaseWakeCursor struct {
	resource string
	after    string
}

func (s *Service) runObjectLeaseWakeLoop(ctx context.Context, fallback time.Duration, poll func(context.Context, string, string) (string, bool)) {
	ticker := time.NewTicker(fallback)
	defer ticker.Stop()
	timer := time.NewTimer(0)
	timer.Stop()
	defer timer.Stop()
	var ready <-chan time.Time
	const maxDirected = 256
	var pending []objectLeaseWakeCursor
	var after string
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case resource := <-s.objectLeaseWakes:
			if len(pending) < maxDirected && !hasInitialObjectLeaseWake(pending, resource) {
				pending = append(pending, objectLeaseWakeCursor{resource: resource})
			}
			if ready == nil {
				timer.Reset(0)
				ready = timer.C
			}
		case <-ready:
			work := pending[0]
			pending = pending[1:]
			next, deferred := poll(ctx, objectLeaseResourcePrefix(work.resource), work.after)
			if deferred || next != "" {
				pending = append(pending, objectLeaseWakeCursor{resource: work.resource, after: next})
			}
			ready = nil
			if len(pending) != 0 {
				delay := time.Duration(0)
				if deferred {
					delay = 100 * time.Millisecond
				}
				timer.Reset(delay)
				ready = timer.C
			}
		case <-ticker.C:
			after, _ = poll(ctx, objectLeaseWaitPrefix, after)
		}
	}
}

func hasInitialObjectLeaseWake(pending []objectLeaseWakeCursor, resource string) bool {
	for _, work := range pending {
		if work.resource == resource && work.after == "" {
			return true
		}
	}
	return false
}

func (s *Service) pollObjectLeaseWakes(ctx context.Context, prefix, after string) (string, bool) {
	if s.recoveryBlocked() {
		return after, true
	}
	const kind = "object_lease_wake"
	unit, release, admitted := s.beginAdmittedUnit(ctx, kind, 2*time.Second, func(admission context.Context) (func(), bool) {
		bounded, cancel := context.WithTimeout(admission, 250*time.Millisecond)
		defer cancel()
		return s.backgroundKindBudget(bounded, kind)
	})
	if !admitted {
		return after, true
	}
	defer release()
	const pageSize = 32
	entries, err := storage.ScanAfter(unit, s.store, prefix, after, pageSize)
	if err != nil {
		s.backgroundEvent("object_lease_wake", "scan_deferred", err)
		return after, true
	}
	for _, entry := range entries {
		if unit.Err() != nil {
			return after, true
		}
		err := s.pollObjectLeaseWait(unit, entry.Key)
		if unit.Err() != nil {
			return after, true
		}
		if err != nil {
			s.backgroundEvent("object_lease_wake", "wake_deferred", err)
		}
		after = entry.Key
	}
	if len(entries) < pageSize {
		return "", false
	}
	return after, false
}
