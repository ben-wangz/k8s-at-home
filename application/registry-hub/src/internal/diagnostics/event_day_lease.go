package diagnostics

import (
	"context"
	"errors"
	"time"

	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
)

const eventDayLeaseTTL = 30 * time.Second

func acquireEventDayLease(ctx context.Context, store storage.Store, date string) (lease.Lease, error) {
	if !validEventDate(date) {
		return lease.Lease{}, storage.ErrCorruptObject
	}
	owner := ID("event-history-day", date, time.Now().UTC().Format(time.RFC3339Nano))
	return lease.NewManager(store).Acquire(ctx, "diagnostics/event-history-day/"+date, owner, eventDayLeaseTTL)
}

func releaseEventDayLease(ctx context.Context, store storage.Store, holder lease.Lease) error {
	err := lease.NewManager(store).Release(ctx, holder)
	if err == lease.ErrLost {
		return storage.ErrLeaseLost
	}
	return err
}

func WithEventDayLease(ctx context.Context, store storage.Store, date string, work func(context.Context) error) error {
	return withEventDayLease(ctx, ctx, store, date, work)
}

func withEventDayLease(ctx, releaseParent context.Context, store storage.Store, date string, work func(context.Context) error) error {
	holder, err := acquireEventDayLease(ctx, store, date)
	if err != nil {
		return err
	}
	bounded, cancel := context.WithDeadline(ctx, holder.ExpiresAt.Add(-time.Second))
	defer cancel()
	guarded := inventory.WithWriteGuard(bounded, func(check context.Context) error {
		return lease.NewManager(store).Validate(check, holder)
	})
	err = work(guarded)
	releaseCtx, cancelRelease := context.WithTimeout(context.WithoutCancel(releaseParent), 2*time.Second)
	defer cancelRelease()
	return errors.Join(err, releaseEventDayLease(releaseCtx, store, holder))
}
