package app

import (
	"context"
	"registry-hub/internal/scheduler"
)

func (s *Service) backgroundBudget(ctx context.Context) (func(), bool) {
	return s.backgroundKindBudget(ctx, "")
}

func (s *Service) backgroundKindBudget(ctx context.Context, kind string) (func(), bool) {
	return s.backgroundKindBudgetWithResource(ctx, kind, nil)
}

func (s *Service) backgroundKindBudgetWithResource(ctx context.Context, kind string, tryResource func() (func(), bool)) (func(), bool) {
	if s.backgroundScheduler != nil && kind != "storage_inventory" {
		class := scheduler.Ordinary
		if scheduledCleanupKind(kind) {
			class = scheduler.Cleanup
		}
		return s.backgroundScheduler.Acquire(ctx, scheduler.Request{
			Key: kind, Class: class, Urgent: urgentBackgroundKind(ctx, kind), Wake: s.backgroundReady[kind], TryResource: tryResource,
		})
	}
	if tryResource != nil {
		return tryResource()
	}
	slots := s.backgroundSlots
	if kind == "storage_inventory" {
		slots = s.collectorSlots
		if s.collectorPace != nil {
			select {
			case <-ctx.Done():
				return nil, false
			case <-s.collectorPace:
			}
		}
	}
	if ctx.Err() != nil {
		return nil, false
	}
	if slots == nil {
		return func() {}, true
	}
	select {
	case slots <- struct{}{}:
		if ctx.Err() != nil {
			<-slots
			return nil, false
		}
		return func() { <-slots }, true
	case <-ctx.Done():
		return nil, false
	}
}

func scheduledCleanupKind(kind string) bool {
	switch kind {
	case "cache_cleanup", "reader_cleanup", "staging_reader_cleanup", "upload_cleanup", "task_cleanup", "terminal_cleanup",
		"download_cleanup", "download_expiry", "download_quota", "storage_orphans":
		return true
	default:
		return retentionCleanupKind(kind)
	}
}

func (s *Service) notifyBackgroundResourceChanged() {
	if s.backgroundScheduler != nil {
		s.backgroundScheduler.ResourceChanged()
	}
}

func queueIdleContext(ctx context.Context, idle bool) context.Context {
	return context.WithValue(ctx, backgroundIdleKey{}, idle)
}
