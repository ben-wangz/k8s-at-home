package app

import (
	"context"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/workqueue"
	"time"
)

const (
	notificationJobPrefix       = workqueue.Prefix + "jobs/notify/"
	notificationRepairEntries   = 16
	notificationRepairInterval  = 500 * time.Millisecond
	notificationRepairSoftTime  = 100 * time.Millisecond
	notificationRepairMaxSkips  = 2
	notificationRepairEntryTime = time.Second
	notificationRepairRetryTime = 2 * time.Second
)

type notificationRepairBudget struct {
	due                time.Time
	skipped            int
	lookupAfterReserve bool
	retryEntry         bool
	dueIndexRecovered  bool
	round              notificationRepairRound
}

func (b *notificationRepairBudget) reserve(now time.Time) bool {
	if b.lookupAfterReserve {
		b.lookupAfterReserve = false
		return false
	}
	reserved := (b.retryEntry || b.skipped >= notificationRepairMaxSkips) && !now.Before(b.due)
	b.lookupAfterReserve = reserved
	return reserved
}

func (b *notificationRepairBudget) run(leader, unit context.Context, s *Service, q workqueue.Queue, cursor *inventory.Cursor, status *workqueue.Status) error {
	b.dueIndexRecovered = false
	start := time.Now()
	if start.Before(b.due) || leader.Err() != nil {
		return nil
	}
	deadline, bounded := unit.Deadline()
	if unit.Err() == context.Canceled {
		return nil
	}
	minimum := notificationRepairSoftTime
	if b.retryEntry {
		minimum = notificationRepairRetryTime
	}
	if unit.Err() != nil || bounded && deadline.Sub(start) < minimum {
		b.addSkip()
		b.due = start.Add(notificationRepairInterval)
		s.metrics.notificationRepairEvent("slice_skipped")
		return nil
	}
	// A claimed job can cancel its poll context. Repair uses the guarded unit.
	b.due = start.Add(notificationRepairInterval)
	b.round.start(s.metrics)
	before, token := cursor.Entities, cursor.Token
	err := b.traverse(unit, s, q, cursor, status, start.Add(notificationRepairSoftTime))
	if leader.Err() != nil || errors.Is(err, lease.ErrLost) {
		b.round.abort(s.metrics)
		s.metrics.notificationRepairEvent("slice_aborted")
		return err
	}
	advanced := cursor.Entities != before || cursor.Token != token
	switch {
	case !advanced && unit.Err() == context.DeadlineExceeded && errors.Is(err, context.DeadlineExceeded):
		b.addSkip()
		s.metrics.notificationRepairEvent("slice_budget_exhausted")
	case err == nil && (advanced || cursor.Done && !b.round.failed):
		b.skipped = 0
	}
	switch {
	case err != nil:
		s.metrics.notificationRepairEvent("slice_failed")
	case cursor.Done:
		s.metrics.notificationRepairEvent("slice_finished_round")
	default:
		s.metrics.notificationRepairEvent("slice_yielded")
	}
	if cursor.Done && !b.round.failed && err == nil {
		b.due = time.Now().Add(time.Minute)
	} else if cursor.Done || err != nil {
		b.due = time.Now().Add(time.Second)
	}
	b.round.page(s.metrics, cursor.Done, err)
	return err
}

func (b *notificationRepairBudget) addSkip() {
	b.skipped = min(b.skipped+1, notificationRepairMaxSkips)
}

func (b *notificationRepairBudget) resume(prior queueSweepCheckpoint) {
	b.skipped = min(prior.RepairSkips, notificationRepairMaxSkips)
	b.retryEntry = prior.RepairRetryEntry
	if prior.RepairFailed == nil {
		// Legacy checkpoints mixed lookup and repair errors. Resume conservatively.
		b.round.failed = prior.ScanFailed
	} else {
		b.round.failed = *prior.RepairFailed
	}
	cursor := prior.Cursor
	if cursor.Entities != 0 || cursor.Token != "" || len(cursor.Entries) != 0 || b.round.failed {
		b.skipped = notificationRepairMaxSkips
	}
}

type notificationRepairRound struct {
	started time.Time
	failed  bool
}

func (r *notificationRepairRound) start(m *metrics) {
	if r.started.IsZero() {
		r.started = time.Now()
		m.startNotificationRepairRound(r.started)
	}
}

func (r *notificationRepairRound) page(m *metrics, done bool, err error) {
	r.failed = r.failed || err != nil
	if done {
		result := "complete"
		if r.failed {
			result = "failed"
		}
		m.finishNotificationRepairRound(r.started, result)
		*r = notificationRepairRound{}
	}
}

func (r *notificationRepairRound) abort(m *metrics) {
	if !r.started.IsZero() {
		m.finishNotificationRepairRound(r.started, "aborted")
		*r = notificationRepairRound{}
	}
}

func nextNotificationPoll(now, due, repair time.Time) time.Time {
	next := now.Add(5 * time.Second) // Discover changes by another process without a local signal.
	if !due.IsZero() && due.Before(next) {
		next = due
	}
	if repair.Before(next) {
		next = repair
	}
	return next
}

func (s *Service) recordNotificationScanIssue(status *workqueue.Status, scan workqueue.NotificationScan) {
	if status.ErrorEntity != scan.SkippedKey || time.Since(status.ErrorAt) >= time.Minute {
		s.backgroundEvent("notify", "index_entry_deferred", scan.SkippedErr)
		recordQueueStatusError(status, scan.SkippedKey, scan.SkippedErr)
	}
}

func notificationQueueTurn(found bool, err error, scan *workqueue.NotificationScan, due, repair time.Time) (time.Time, bool) {
	now := time.Now()
	switch {
	case found:
		return time.Time{}, false
	case err != nil:
		return now.Add(time.Second), false
	case scan.More() || !now.Before(repair):
		return time.Time{}, false
	case scan.SkippedErr != nil:
		return nextNotificationPoll(now, due, now.Add(time.Second)), false
	default:
		return nextNotificationPoll(now, due, repair), true
	}
}
