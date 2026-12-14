package app

import (
	"context"
	"sync"
	"time"
)

const (
	objectLeaseWakeDirected = "object_lease_wake"
	objectLeaseWakeFallback = "object_lease_wake_fallback"
	objectLeaseWakeLimit    = 256
)

type objectLeaseWakeHint struct {
	resource string
	at       time.Time
}

type objectLeaseWakeCursor struct {
	resource   string
	after      string
	unservedAt time.Time
	rescanAt   time.Time
}

type objectLeaseWakePage struct {
	prefix, after string
	start         *objectLeaseWakeStart
}

type objectLeaseWakeStart struct {
	done chan struct{}
	at   time.Time
}

type objectLeaseWakeResult struct {
	after    string
	deferred bool
}

type objectLeaseWakeScan func(ctx context.Context, prefix, after string) (next string, deferred bool)

func (s *Service) signalObjectLeaseRelease(resource string) {
	select {
	case s.objectLeaseWakes <- objectLeaseWakeHint{resource, time.Now()}:
	default:
		s.metrics.recordObjectLeaseHint("dropped_ingress")
	}
}

func (s *Service) runObjectLeaseWakes(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	s.runObjectLeaseWakeLoop(ctx, ticker.C, s.scanObjectLeaseWakePage)
}

func (s *Service) runObjectLeaseWakeLoop(ctx context.Context, ticks <-chan time.Time, scan objectLeaseWakeScan) {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	directedPages, directedResults := s.startObjectLeaseWakeLane(ctx, &workers, objectLeaseWakeDirected, scan)
	fallbackPages, fallbackResults := s.startObjectLeaseWakeLane(ctx, &workers, objectLeaseWakeFallback, scan)
	defer func() {
		cancel()
		workers.Wait()
		s.metrics.setOldestObjectLeaseHint(time.Time{})
	}()

	retry := time.NewTimer(time.Hour)
	retry.Stop()
	defer retry.Stop()
	var retryDue <-chan time.Time
	var scanStarted <-chan struct{}
	var directed objectLeaseDirectedQueue
	var fallbackBusy, fallbackDue bool
	var fallbackAfter string
	for ctx.Err() == nil {
		var sendDirected, sendFallback chan<- objectLeaseWakePage
		var page objectLeaseWakePage
		if directed.active == nil && retryDue == nil && len(directed.ready) > 0 {
			cursor := directed.ready[0]
			page = objectLeaseWakePage{objectLeaseResourcePrefix(cursor.resource), cursor.after, &objectLeaseWakeStart{done: make(chan struct{})}}
			sendDirected = directedPages
		}
		if fallbackDue && !fallbackBusy {
			sendFallback = fallbackPages
		}
		select {
		case <-ctx.Done():
			return
		case hint := <-s.objectLeaseWakes:
			s.metrics.recordObjectLeaseHint(directed.add(hint))
			s.metrics.setOldestObjectLeaseHint(directed.oldest())
		case sendDirected <- page:
			directed.active = directed.ready[0]
			directed.ready = directed.ready[1:]
			directed.started = page.start
			scanStarted = page.start.done
		case <-scanStarted:
			scanStarted = nil
			s.metrics.setOldestObjectLeaseHint(directed.oldest())
		case result := <-directedResults:
			scanStarted = nil
			// Coalesce hints already queued during this page before retiring its cursor.
			for range len(s.objectLeaseWakes) {
				s.metrics.recordObjectLeaseHint(directed.add(<-s.objectLeaseWakes))
			}
			if at := directed.started.timestamp(); !at.IsZero() {
				s.metrics.observeObjectLeaseHint(directed.active.unservedAt, at)
			}
			directed.finish(result)
			s.metrics.setOldestObjectLeaseHint(directed.oldest())
			if result.deferred {
				retry.Reset(100 * time.Millisecond)
				retryDue = retry.C
			}
		case <-retryDue:
			retryDue = nil
		case <-ticks:
			fallbackDue = true
		case sendFallback <- objectLeaseWakePage{prefix: objectLeaseWaitPrefix, after: fallbackAfter}:
			fallbackDue, fallbackBusy = false, true
		case result := <-fallbackResults:
			fallbackAfter, fallbackBusy = result.after, false
		}
	}
}

func (s *Service) startObjectLeaseWakeLane(ctx context.Context, workers *sync.WaitGroup, kind string, scan objectLeaseWakeScan) (chan<- objectLeaseWakePage, <-chan objectLeaseWakeResult) {
	pages := make(chan objectLeaseWakePage)
	results := make(chan objectLeaseWakeResult)
	workers.Go(func() {
		if kind == objectLeaseWakeFallback {
			ctx = context.WithValue(ctx, objectLeaseWakeRetriesKey{}, &objectLeaseWakeRetries{})
		}
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case page := <-pages:
				result := s.pollObjectLeaseWakes(ctx, kind, page, scan)
				select {
				case results <- result:
				case <-ctx.Done():
					return
				}
			}
		}
	})
	return pages, results
}

type objectLeaseDirectedQueue struct {
	byResource map[string]*objectLeaseWakeCursor
	ready      []*objectLeaseWakeCursor
	active     *objectLeaseWakeCursor
	started    *objectLeaseWakeStart
}

func (q *objectLeaseDirectedQueue) add(hint objectLeaseWakeHint) string {
	if cursor := q.byResource[hint.resource]; cursor != nil {
		var started time.Time
		if cursor == q.active {
			started = q.started.timestamp()
		}
		if cursor.after != "" || !started.IsZero() && !hint.at.Before(started) {
			cursor.rescanAt = oldestWakeHint(cursor.rescanAt, hint.at)
		} else {
			cursor.unservedAt = oldestWakeHint(cursor.unservedAt, hint.at)
		}
		return "coalesced"
	}
	if len(q.byResource) >= objectLeaseWakeLimit {
		return "dropped_capacity"
	}
	if q.byResource == nil {
		q.byResource = make(map[string]*objectLeaseWakeCursor)
	}
	cursor := &objectLeaseWakeCursor{resource: hint.resource, unservedAt: hint.at}
	q.byResource[hint.resource] = cursor
	q.ready = append(q.ready, cursor)
	return "accepted"
}

func (q *objectLeaseDirectedQueue) finish(result objectLeaseWakeResult) {
	cursor := q.active
	if !q.started.timestamp().IsZero() {
		cursor.unservedAt = time.Time{}
	}
	q.active, q.started = nil, nil
	cursor.after = result.after
	if result.deferred || result.after != "" {
		q.ready = append(q.ready, cursor)
	} else if !cursor.rescanAt.IsZero() {
		cursor.unservedAt, cursor.rescanAt = cursor.rescanAt, time.Time{}
		q.ready = append(q.ready, cursor)
	} else {
		delete(q.byResource, cursor.resource)
	}
}

func (q *objectLeaseDirectedQueue) oldest() time.Time {
	var oldest time.Time
	for _, cursor := range q.byResource {
		oldest = oldestWakeHint(oldest, cursor.rescanAt)
		if cursor != q.active || q.started.timestamp().IsZero() {
			oldest = oldestWakeHint(oldest, cursor.unservedAt)
		}
	}
	return oldest
}

func (start *objectLeaseWakeStart) timestamp() time.Time {
	if start != nil {
		select {
		case <-start.done:
			return start.at
		default:
		}
	}
	return time.Time{}
}

func oldestWakeHint(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}
