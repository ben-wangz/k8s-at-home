package scheduler

type Permit struct {
	releaseSlot, releaseAll func()
}

// ReleaseScheduling yields shared capacity while retaining any external resource.
func (p Permit) ReleaseScheduling() { p.releaseSlot() }

func (p Permit) Release() { p.releaseAll() }

func (s *Scheduler) release(w *waiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.returnCapacity(w.Class)
	s.dispatch()
}
