package app

import (
	"context"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
)

const notificationDependency = "dependency_notification"

type notificationWaitLink struct {
	ParentID string `json:"parentID"`
	RootID   string `json:"rootID"`
}

func notificationWaitKey(childID string) string {
	return workqueue.Prefix + "notification-waits/" + childID + ".json"
}

func (s *Service) notificationChild(ctx context.Context, parent *workqueue.Job, p *notificationProgress, rootID string) error {
	q := s.backgroundQueue()
	link := notificationWaitLink{ParentID: parent.ID, RootID: rootID}
	source := link.ParentID + "/" + link.RootID
	if p.Phase < 2 {
		_, err := q.Enqueue(ctx, "wake_root", source, rootID, parent.CreatedAt)
		return err
	}
	child, err := q.Lookup(ctx, "wake_root", source, rootID)
	if errors.Is(err, storage.ErrNotFound) {
		child, err = q.Enqueue(ctx, "wake_root", source, rootID, parent.CreatedAt)
	}
	if err != nil {
		return err
	}
	switch child.State {
	case "done":
		if p.WaitingWorkID == child.ID {
			if entry, err := s.store.Head(ctx, notificationWaitKey(child.ID)); err == nil && inventory.ValidateWriteGuard(ctx) == nil {
				_ = s.store.DeleteIfMatch(ctx, entry.Key, entry.Version)
			}
		}
		p.ConfirmedTargets++
		p.WaitingWorkID = ""
		return nil
	case "failed":
		p.WaitingWorkID = child.ID
		parent.ResponsibleWorkKind, parent.ResponsibleWorkID = child.Kind, child.ID
		return workqueue.ErrDependencyFailed
	case "pending", "retry_wait", "running":
		if err := inventory.Update(ctx, s.store, notificationWaitKey(child.ID), func(old *notificationWaitLink) error {
			if old.ParentID != "" && *old != link {
				return storage.ErrCorruptObject
			}
			*old = link
			return nil
		}); err != nil {
			return err
		}
		p.WaitingWorkID = child.ID
		return &workqueue.DependencyWait{Reason: notificationDependency, Generation: child.ID, WorkKind: child.Kind, WorkID: child.ID}
	default:
		return storage.ErrCorruptObject
	}
}

func (s *Service) finishBackgroundJob(ctx context.Context, q workqueue.Queue, job *workqueue.Job, progress any, done bool, cause error) error {
	if err := q.Finish(ctx, job, progress, done, cause); err != nil {
		return err
	}
	var childID string
	switch {
	case job.Kind == "notify" && job.WaitReason == notificationDependency:
		// Recheck after the wait is durable to cover a terminal child that raced registration.
		childID = job.ResponsibleWorkID
	case job.Kind == "wake_root" && (job.State == "done" || job.State == "failed"):
		childID = job.ID
	}
	if childID != "" {
		if err := s.wakeNotificationParent(ctx, q, childID); err != nil {
			s.backgroundEvent("notify", "dependency_wake_deferred", err)
		}
	}
	return nil
}

func (s *Service) wakeNotificationParent(ctx context.Context, q workqueue.Queue, childID string) error {
	key := notificationWaitKey(childID)
	link, version, err := inventory.Read[notificationWaitLink](ctx, s.store, key)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	source := link.ParentID + "/" + link.RootID
	if workqueue.ID("wake_root", source) != childID {
		return storage.ErrCorruptObject
	}
	child, err := q.Lookup(ctx, "wake_root", source, link.RootID)
	if err != nil || child.State != "done" && child.State != "failed" {
		return err
	}
	parent, err := q.Read(ctx, "notify", link.ParentID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	if parent.State == "running" {
		return nil
	}
	if parent.State == "pending" && parent.WaitReason == notificationDependency && parent.DependencyGeneration == childID && parent.ResponsibleWorkKind == "wake_root" && parent.ResponsibleWorkID == childID {
		if err := q.ResumeDependency(ctx, &parent); err != nil {
			return err
		}
	}
	if err := inventory.ValidateWriteGuard(ctx); err != nil {
		return err
	}
	err = s.store.DeleteIfMatch(ctx, key, version)
	if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrConditionFailed) {
		return nil
	}
	return err
}
