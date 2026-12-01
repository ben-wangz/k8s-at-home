package scheduler

import "time"

type candidate struct {
	index  int
	class  Class
	urgent bool
	age    time.Duration
}

type policy interface {
	selectCandidate([]candidate, int, bool) int
}

type rotationPolicy struct{}

func (*rotationPolicy) selectCandidate(candidates []candidate, urgentBurst int, ordinaryTurnDue bool) int {
	cleanup, urgent, maintenance := -1, -1, -1
	for i, candidate := range candidates {
		if candidate.class == Cleanup {
			if cleanup < 0 {
				cleanup = i
			}
			continue
		}
		if candidate.urgent && urgent < 0 {
			urgent = i
		} else if !candidate.urgent && maintenance < 0 {
			maintenance = i
		}
	}
	// A fast cleanup can finish before the tick that would have filled the spare slot.
	if cleanup >= 0 && (!ordinaryTurnDue || urgent < 0 && maintenance < 0) {
		return cleanup
	}
	if maintenance >= 0 && (urgent < 0 || urgentBurst >= 3 || urgentBurst > 0 && candidates[maintenance].age >= 2*time.Second) {
		return maintenance
	}
	return urgent
}
