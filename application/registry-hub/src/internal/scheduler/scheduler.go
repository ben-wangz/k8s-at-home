package scheduler

import (
	"context"
	"slices"
	"sync"
	"time"
)

type Class uint8

const (
	Ordinary Class = iota
	Cleanup
)

type Request struct {
	Key    string
	Class  Class
	Urgent bool
	Wake   <-chan struct{}
	// TryResource attempts to acquire external capacity without blocking.
	TryResource func() (func(), bool)
}

type waiter struct {
	Request
	ctx                       context.Context
	ready                     chan struct{}
	since                     time.Time
	granted                   bool
	blocked                   bool
	order, resourceGeneration uint64
}

type Scheduler struct {
	mu                        sync.Mutex
	capacity, cleanupLimit    int
	running, runningCleanup   int
	urgentBurst               int
	paced, credit             bool
	provisional               bool
	ordinaryTurnDue           bool
	now                       func() time.Time
	policy                    policy
	grants                    [2][2]uint64
	waiters                   []*waiter
	order, resourceGeneration uint64
}

func New(capacity, cleanupLimit int, paced bool) *Scheduler {
	return &Scheduler{
		capacity: capacity, cleanupLimit: cleanupLimit, paced: paced,
		now: time.Now, policy: &rotationPolicy{},
	}
}

func (s *Scheduler) Acquire(ctx context.Context, request Request) (func(), bool) {
	permit, ok := s.AcquirePermit(ctx, request)
	if !ok {
		return nil, false
	}
	return permit.Release, true
}

func (s *Scheduler) AcquirePermit(ctx context.Context, request Request) (Permit, bool) {
	s.mu.Lock()
	if ctx.Err() != nil {
		s.mu.Unlock()
		return Permit{}, false
	}
	s.order++
	w := &waiter{Request: request, ctx: ctx, ready: make(chan struct{}), since: s.now(), order: s.order}
	w.Urgent = w.Urgent || len(w.Wake) > 0
	s.waiters = append(s.waiters, w)
	s.dispatch()
	s.mu.Unlock()

	for {
		select {
		case <-w.ready:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			s.cancel(w)
			return Permit{}, false
		}
		var releaseResource func()
		if w.TryResource != nil {
			var acquired bool
			releaseResource, acquired = w.TryResource()
			if !acquired {
				s.deferResource(w)
				continue
			}
		}
		if ctx.Err() != nil {
			if releaseResource != nil {
				releaseResource()
			}
			s.cancel(w)
			return Permit{}, false
		}
		if w.TryResource != nil {
			s.mu.Lock()
			s.provisional = false
			s.recordGrant(w)
			s.dispatch()
			s.mu.Unlock()
		}
		releaseSlot := sync.OnceFunc(func() { s.release(w) })
		return Permit{releaseSlot: releaseSlot, releaseAll: sync.OnceFunc(func() {
			if releaseResource != nil {
				releaseResource()
			}
			releaseSlot()
		})}, true
	}
}

func (s *Scheduler) cancel(w *waiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w.granted {
		s.returnProvisional(w)
	} else if index := slices.Index(s.waiters, w); index >= 0 {
		s.waiters = slices.Delete(s.waiters, index, index+1)
	}
	s.dispatch()
}

func (s *Scheduler) deferResource(w *waiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.returnProvisional(w)
	if w.ctx.Err() == nil {
		w.ready = make(chan struct{})
		w.blocked = w.resourceGeneration == s.resourceGeneration
		index := len(s.waiters)
		for i, other := range s.waiters {
			if other.order > w.order {
				index = i
				break
			}
		}
		s.waiters = slices.Insert(s.waiters, index, w)
	}
	s.dispatch()
}

func (s *Scheduler) returnProvisional(w *waiter) {
	s.returnCapacity(w.Class)
	w.granted = false
	if w.TryResource != nil && s.paced {
		s.provisional = false
		s.credit = true
	}
}

func (s *Scheduler) ResourceChanged() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resourceGeneration++
	for _, w := range s.waiters {
		w.blocked = false
	}
	s.dispatch()
}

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
