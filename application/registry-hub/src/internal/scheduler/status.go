package scheduler

import "time"

type QueueStatus struct {
	Pending, Running, Blocked int
	OldestWait                time.Duration
}

func (s *Scheduler) Status(class Class) QueueStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	status := QueueStatus{Running: s.runningCleanup}
	if class == Ordinary {
		status.Running = s.running - s.runningCleanup
	}
	now := s.now()
	for _, w := range s.waiters {
		if w.Class == class && w.ctx.Err() == nil {
			if w.blocked {
				status.Blocked++
				continue
			}
			status.Pending++
			status.OldestWait = max(status.OldestWait, now.Sub(w.since))
		}
	}
	return status
}
