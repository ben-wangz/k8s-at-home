package app

import (
	"context"
	"errors"
	"time"

	"registry-hub/internal/storage"
)

const objectLeaseWakePageSize = 32

type objectLeaseWakeRetriesKey struct{}

// The fallback lane retries timed-out entries from one ordinary page in order.
// Links remain durable if a retry fails or the process stops before serving it.
type objectLeaseWakeRetries struct {
	keys [objectLeaseWakePageSize]string
	n    int
}

func (r *objectLeaseWakeRetries) add(key string) {
	r.keys[r.n] = key
	r.n++
}

func (r *objectLeaseWakeRetries) pop() {
	r.n--
	copy(r.keys[:r.n], r.keys[1:r.n+1])
	r.keys[r.n] = ""
}

func (s *Service) tryObjectLeaseWakePage() (func(), bool) {
	if !s.objectLeasePageRunning.CompareAndSwap(false, true) {
		return nil, false
	}
	return func() {
		s.objectLeasePageRunning.Store(false)
		s.notifyBackgroundResourceChanged()
	}, true
}

func (s *Service) admitObjectLeaseWakePage(ctx context.Context, kind string) (func(), bool) {
	if s.backgroundScheduler != nil {
		return s.backgroundKindBudgetWithResource(ctx, kind, s.tryObjectLeaseWakePage)
	}
	if ctx.Err() != nil {
		return nil, false
	}
	pageDone, ok := s.tryObjectLeaseWakePage()
	if !ok {
		return nil, false
	}
	slots := s.backgroundSlots
	if slots != nil {
		select {
		case slots <- struct{}{}:
		default:
			pageDone()
			return nil, false
		}
	}
	return func() {
		if slots != nil {
			<-slots
		}
		pageDone()
	}, true
}

func (s *Service) pollObjectLeaseWakes(ctx context.Context, kind string, page objectLeaseWakePage, scan objectLeaseWakeScan) objectLeaseWakeResult {
	if s.recoveryBlocked() {
		s.metrics.recordObjectLeaseWake(kind, "deferred")
		return objectLeaseWakeResult{page.after, true}
	}
	unit, release, admitted := s.beginAdmittedUnit(ctx, kind, 2*time.Second, func(admission context.Context) (func(), bool) {
		return s.admitObjectLeaseWakePage(admission, kind)
	})
	if !admitted {
		s.metrics.recordObjectLeaseWake(kind, "deferred")
		return objectLeaseWakeResult{page.after, true}
	}
	defer release()
	if unit.Err() != nil || s.recoveryBlocked() {
		s.metrics.recordObjectLeaseWake(kind, "deferred")
		return objectLeaseWakeResult{page.after, true}
	}
	if retries, _ := unit.Value(objectLeaseWakeRetriesKey{}).(*objectLeaseWakeRetries); retries != nil && retries.n > 0 {
		s.metrics.recordObjectLeaseWake(kind, "entry_retry")
	} else {
		s.metrics.recordObjectLeaseWake(kind, "page_attempted")
	}
	if page.start != nil {
		page.start.at = time.Now()
		close(page.start.done)
	}
	after, deferred := scan(unit, page.prefix, page.after)
	if deferred {
		s.metrics.recordObjectLeaseWake(kind, "deferred")
	}
	return objectLeaseWakeResult{after, deferred}
}

func (s *Service) scanObjectLeaseWakePage(ctx context.Context, prefix, after string) (string, bool) {
	if ctx.Err() != nil || s.recoveryBlocked() {
		return after, true
	}
	retries, _ := ctx.Value(objectLeaseWakeRetriesKey{}).(*objectLeaseWakeRetries)
	if retries != nil && retries.n > 0 {
		// Re-read the durable link even if the previous write had an unknown outcome.
		s.pollObjectLeaseWakeEntry(ctx, retries.keys[0])
		if objectLeaseWakeInterrupted(ctx) || s.recoveryBlocked() {
			return after, true
		}
		retries.pop()
		return after, ctx.Err() != nil
	}
	entries, err := storage.ScanAfter(ctx, s.store, prefix, after, objectLeaseWakePageSize)
	if err != nil {
		s.recordObjectLeaseWakeEntry(ctx, "scan_error")
		s.backgroundEvent(objectLeaseWakeKind(ctx), "scan_deferred", err)
		return after, true
	}
	hadFailure := false
	for _, entry := range entries {
		if ctx.Err() != nil || s.recoveryBlocked() {
			return after, true
		}
		entryCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		err := s.pollObjectLeaseWakeEntry(entryCtx, entry.Key)
		entryTimeout := errors.Is(err, context.DeadlineExceeded) && entryCtx.Err() == context.DeadlineExceeded
		cancel()
		hadFailure = hadFailure || err != nil
		if objectLeaseWakeInterrupted(ctx) || s.recoveryBlocked() || (retries == nil && ctx.Err() != nil) {
			return after, true
		}
		// A slow list can leave less than 500ms. Retry the attempted link on a
		// fresh fallback permit and resume after it, even if this page expired.
		if retries != nil && err != nil && (entryTimeout || ctx.Err() != nil || errors.Is(err, storage.ErrUnknownCommit)) {
			retries.add(entry.Key)
		}
		after = entry.Key
	}
	if !hadFailure && ctx.Err() == nil && !s.recoveryBlocked() {
		s.metrics.completeObjectLeasePage(objectLeaseWakeKind(ctx))
	}
	if ctx.Err() != nil || s.recoveryBlocked() {
		return after, true
	}
	if len(entries) < objectLeaseWakePageSize {
		return "", false
	}
	return after, false
}

func objectLeaseWakeInterrupted(ctx context.Context) bool {
	if ctx.Err() == context.Canceled {
		return true
	}
	if parent, ok := ctx.Value(backgroundParentKey{}).(context.Context); ok {
		deadline, bounded := parent.Deadline()
		return parent.Err() != nil || bounded && !time.Now().Before(deadline)
	}
	return false
}

func (s *Service) pollObjectLeaseWakeEntry(ctx context.Context, key string) error {
	err := s.pollObjectLeaseWait(ctx, key)
	if err != nil {
		s.recordObjectLeaseWakeEntry(ctx, "entry_error")
		s.backgroundEvent(objectLeaseWakeKind(ctx), "wake_deferred", err)
	}
	return err
}

func objectLeaseWakeKind(ctx context.Context) string {
	identity, _ := ctx.Value(diagnosticContextKey{}).(backgroundDiagnosticContext)
	switch identity.Kind {
	case objectLeaseWakeDirected, objectLeaseWakeFallback:
		return identity.Kind
	default:
		return ""
	}
}

func (s *Service) recordObjectLeaseWakeEntry(ctx context.Context, event string) {
	s.metrics.recordObjectLeaseWake(objectLeaseWakeKind(ctx), event)
}
