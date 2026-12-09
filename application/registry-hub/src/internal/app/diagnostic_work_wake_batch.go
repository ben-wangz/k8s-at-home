package app

import (
	"context"
	"sync"
	"time"
)

const diagnosticWorkWakeBatchSize = 100

type diagnosticWorkWakeBatch struct {
	mu      sync.Mutex
	pending map[string]time.Time
	ready   chan struct{}
}

func (b *diagnosticWorkWakeBatch) remove(key string) {
	b.mu.Lock()
	delete(b.pending, key)
	b.mu.Unlock()
}

func (b *diagnosticWorkWakeBatch) take() map[string]time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	pending := b.pending
	b.pending = nil
	return pending
}

func (s *Service) deferDiagnosticWorkWake(key string, committedAt time.Time) {
	batch := &s.diagnosticWorkWakes
	batch.mu.Lock()
	defer batch.mu.Unlock()
	if _, exists := batch.pending[key]; exists || len(batch.pending) >= diagnosticWorkWakeBatchSize {
		return
	}
	if batch.pending == nil {
		batch.pending = make(map[string]time.Time)
	}
	batch.pending[key] = committedAt
	if len(batch.pending) == diagnosticWorkWakeBatchSize {
		select {
		case batch.ready <- struct{}{}:
		default:
		}
	}
}

func (s *Service) runDiagnosticWorkWakeBatch(ctx context.Context) {
	ticker := time.NewTicker(s.diagnosticsConfig().OrdinaryWorkWakeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.diagnosticWorkWakes.ready:
		}
		for key, committedAt := range s.diagnosticWorkWakes.take() {
			s.enqueueDiagnosticSourceWake(key, committedAt)
		}
	}
}
