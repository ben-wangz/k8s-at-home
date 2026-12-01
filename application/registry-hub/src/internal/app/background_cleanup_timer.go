package app

import (
	"context"
	"sync"
	"time"
)

type cleanupTimers struct {
	mu      sync.Mutex
	pending map[chan struct{}]time.Time
	changed chan struct{}
}

func newCleanupTimers() *cleanupTimers {
	return &cleanupTimers{pending: make(map[chan struct{}]time.Time), changed: make(chan struct{}, 1)}
}

func (t *cleanupTimers) register(at time.Time) (<-chan struct{}, func()) {
	wake := make(chan struct{})
	t.mu.Lock()
	t.pending[wake] = at
	t.mu.Unlock()
	t.notify()
	return wake, func() {
		t.mu.Lock()
		delete(t.pending, wake)
		t.mu.Unlock()
		t.notify()
	}
}

func (t *cleanupTimers) notify() {
	select {
	case t.changed <- struct{}{}:
	default:
	}
}

func (t *cleanupTimers) fireDue(now time.Time) (next time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for wake, due := range t.pending {
		if !due.After(now) {
			delete(t.pending, wake)
			close(wake)
		} else if next.IsZero() || due.Before(next) {
			next = due
		}
	}
	return next
}

func (t *cleanupTimers) run(ctx context.Context) {
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		timer.Stop()
		var due <-chan time.Time
		if next := t.fireDue(time.Now()); !next.IsZero() {
			timer.Reset(time.Until(next))
			due = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case <-t.changed:
		case <-due:
		}
	}
}

type cleanupWake uint8

const (
	cleanupDue cleanupWake = iota
	cleanupSourceWake
	cleanupRetryWake
	cleanupStopped
)

func (s *Service) waitForCleanup(ctx context.Context, kind string, due time.Time, source, retry <-chan struct{}) cleanupWake {
	select {
	case <-ctx.Done():
		return cleanupStopped
	case <-source:
		return cleanupSourceWake
	case <-retry:
		return cleanupRetryWake
	default:
	}
	if !due.After(time.Now()) {
		return cleanupDue
	}
	if kind != "" {
		s.updateWorker(kind, func(state *workerStatus) { state.NextEligibleAt = due.UTC() })
		defer s.updateWorker(kind, func(state *workerStatus) { state.NextEligibleAt = time.Time{} })
	}
	if s.cleanupTimers != nil {
		wake, forget := s.cleanupTimers.register(due)
		defer forget()
		select {
		case <-ctx.Done():
			return cleanupStopped
		case <-source:
			return cleanupSourceWake
		case <-retry:
			return cleanupRetryWake
		case <-wake:
			return cleanupDue
		}
	}
	timer := time.NewTimer(time.Until(due))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return cleanupStopped
	case <-source:
		return cleanupSourceWake
	case <-retry:
		return cleanupRetryWake
	case <-timer.C:
		return cleanupDue
	}
}
