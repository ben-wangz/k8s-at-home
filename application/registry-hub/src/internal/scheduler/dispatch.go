package scheduler

import (
	"slices"
	"time"
)

func (s *Scheduler) Promote(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.waiters {
		if w.Key == key {
			w.Urgent = true
		}
	}
	s.dispatch()
}

// Tick makes one dispatch available. Idle ticks accumulate at most one credit.
func (s *Scheduler) Tick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.credit = true
	s.dispatch()
}

func (s *Scheduler) dispatch() {
	for s.running < s.capacity && len(s.waiters) > 0 && (!s.paced || s.credit && !s.provisional) {
		index := s.selectWaiter(s.now())
		if index < 0 {
			return
		}
		w := s.waiters[index]
		s.waiters = slices.Delete(s.waiters, index, index+1)
		if w.ctx.Err() != nil {
			continue
		}
		s.credit = false
		s.running++
		if w.Class == Cleanup {
			s.runningCleanup++
		}
		if w.TryResource == nil {
			s.recordGrant(w)
		} else if s.paced {
			s.provisional = true
		}
		w.granted = true
		w.resourceGeneration = s.resourceGeneration
		close(w.ready)
	}
}

// Grants reports committed scheduler grants since process start.
func (s *Scheduler) Grants(class Class, urgent bool) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	classIndex, urgencyIndex := grantBucket(class, urgent)
	return s.grants[classIndex][urgencyIndex]
}

func grantBucket(class Class, urgent bool) (classIndex, urgencyIndex int) {
	if class == Cleanup {
		classIndex = 1
	}
	if urgent {
		urgencyIndex = 1
	}
	return
}

func (s *Scheduler) recordGrant(w *waiter) {
	classIndex, urgencyIndex := grantBucket(w.Class, w.Urgent)
	s.grants[classIndex][urgencyIndex]++
	if w.Class == Cleanup {
		s.ordinaryTurnDue = s.paced && s.capacity > 1 && s.running == s.runningCleanup
	} else {
		s.ordinaryTurnDue = false
		if w.Urgent {
			s.urgentBurst = min(3, s.urgentBurst+1)
		} else {
			s.urgentBurst = 0
		}
	}
}

func (s *Scheduler) selectWaiter(now time.Time) int {
	candidates := make([]candidate, 0, len(s.waiters))
	for i, w := range s.waiters {
		if !w.blocked && w.ctx.Err() == nil && (w.Class != Cleanup || s.runningCleanup < s.cleanupLimit) {
			candidates = append(candidates, candidate{index: i, class: w.Class, urgent: w.Urgent, age: now.Sub(w.since)})
		}
	}
	selected := s.policy.selectCandidate(candidates, s.urgentBurst, s.ordinaryTurnDue)
	if selected < 0 || selected >= len(candidates) {
		return -1
	}
	return candidates[selected].index
}

func (s *Scheduler) returnCapacity(class Class) {
	s.running--
	if class == Cleanup {
		s.runningCleanup--
	}
}
