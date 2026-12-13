package idlewritebudget

import (
	"errors"
	"fmt"
	"strings"
)

func (w *window) compute(before, after map[string]string) {
	w.Seconds = w.End.At.Sub(w.Start.At).Seconds()
	if w.Seconds <= 0 || w.Start.At.IsZero() || w.End.At.IsZero() {
		w.Seconds = 0
		return
	}
	w.StatementsPerSecond = float64(w.End.DML-w.Start.DML) / w.Seconds
	w.RowsPerSecond = float64(w.End.Rows-w.Start.Rows) / w.Seconds
	w.CommitsPerSecond = float64(w.End.Commits-w.Start.Commits) / w.Seconds
	w.WALBytesPerSecond = float64(w.End.WAL-w.Start.WAL) / w.Seconds
	w.TimedCheckpoints, w.RequestedCheckpoints = w.End.Timed-w.Start.Timed, w.End.Requested-w.Start.Requested
	w.MergedCheckpoints, w.LegacyCheckpoints = w.End.Batch-w.Start.Batch, w.End.Legacy-w.Start.Legacy
	if before != nil && after != nil {
		w.Prefixes = attribute(before, after, w.Seconds)
	}
}

type budgetError struct{ rate float64 }

func (e budgetError) Error() string {
	return fmt.Sprintf("idle DML budget exceeded: %.3f statements/s (limit 5/s)", e.rate)
}

func retryIdleWindow(attempt int, err error) bool {
	var budget budgetError
	return attempt == 1 && errors.As(err, &budget) && budget.rate > 5 && budget.rate <= 7
}

func (w window) validate() error {
	if w.Seconds < idleDuration.Seconds() {
		return errors.New("idle sample was shorter than ten minutes")
	}
	if w.Start.StatsReset != w.End.StatsReset || w.Start.WALReset != w.End.WALReset || w.Start.StatementsReset != w.End.StatementsReset || w.Start.CheckpointReset != w.End.CheckpointReset || w.Start.Startup != w.End.Startup || min(w.StatementsPerSecond, w.RowsPerSecond, w.CommitsPerSecond, w.WALBytesPerSecond) < 0 || min(w.TimedCheckpoints, w.RequestedCheckpoints, w.MergedCheckpoints, w.LegacyCheckpoints) < 0 {
		return errors.New("database counters reset during idle window")
	}
	for _, state := range []idleState{w.Before, w.Middle, w.After} {
		if state.Tasks+state.Jobs+state.RunningJobs+state.Sessions != 0 {
			return fmt.Errorf("sample was not idle: %+v", state)
		}
	}
	if w.End.Starts != w.Start.Starts || w.End.Finishes != w.Start.Finishes {
		return fmt.Errorf("queue activity during window: starts=%d finishes=%d", w.End.Starts-w.Start.Starts, w.End.Finishes-w.Start.Finishes)
	}
	if steadilyGrows(w.Before.CleanupPending, w.Middle.CleanupPending, w.After.CleanupPending) || steadilyGrows(w.Before.SchedulerCleanupPending, w.Middle.SchedulerCleanupPending, w.After.SchedulerCleanupPending) {
		return errors.New("cleanup backlog grew throughout the window")
	}
	if w.FinalDrops != w.InitialDrops {
		return fmt.Errorf("diagnostic gaps or drop counters changed: %+v to %+v", w.InitialDrops, w.FinalDrops)
	}
	if w.LegacyCheckpoints != 0 || float64(w.MergedCheckpoints) > w.Seconds/30 {
		return fmt.Errorf("queue checkpoints exceeded budget: merged=%d legacy=%d in %.3fs", w.MergedCheckpoints, w.LegacyCheckpoints, w.Seconds)
	}
	if w.StatementsPerSecond > 5 {
		return budgetError{w.StatementsPerSecond}
	}
	return nil
}

func steadilyGrows(first, middle, last int64) bool { return first < middle && middle < last }

func attribute(before, after map[string]string, seconds float64) map[string]prefixDelta {
	result := map[string]prefixDelta{}
	bump := func(key string, added, changed, deleted int) {
		parts := strings.Split(key, "/")
		depth := min(2, len(parts))
		if strings.HasPrefix(key, "leases/background/") || strings.HasPrefix(key, "background/v1/") || strings.HasPrefix(key, "diagnostics/") {
			depth = min(3, len(parts))
		}
		prefix := strings.Join(parts[:depth], "/")
		value := result[prefix]
		value.Inserted += added
		value.Updated += changed
		value.Deleted += deleted
		value.ChangedKeysPerSecond = float64(value.Inserted+value.Updated+value.Deleted) / seconds
		result[prefix] = value
	}
	for key, value := range after {
		if old, ok := before[key]; !ok {
			bump(key, 1, 0, 0)
		} else if old != value {
			bump(key, 0, 1, 0)
		}
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			bump(key, 0, 0, 1)
		}
	}
	return result
}
