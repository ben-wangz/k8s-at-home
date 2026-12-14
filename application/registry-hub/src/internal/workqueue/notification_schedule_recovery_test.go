package workqueue

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
	"registry-hub/internal/storage/filesystem"
)

func TestNotificationScheduleClaimRecoveryAcrossStores(t *testing.T) {
	for _, backend := range []string{"filesystem", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			open := notificationRecoveryStore(t, backend)
			a, b := Queue{Store: open()}, Queue{Store: open()}
			now := time.Now().UTC()
			// Start with a pre-upgrade running job and no index. The repair sweep
			// can reconstruct the legacy key before the first new-code claim.
			old := seedLegacyNotification(t, a, "recovery", now.Add(-time.Hour))
			if err := inventory.Update(ctx, a.Store, Key(old.Kind, old.ID), func(job *Job) error {
				job.State, job.LeaseUntil, job.Fence = "running", now.Add(-time.Second), 3
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			old = mustReadNotification(t, a, old.ID)
			if err := a.RepairNotificationSchedule(ctx, old); err != nil {
				t.Fatal(err)
			}
			aJob := findScheduledNotification(t, a, now, old.ID)
			bJob := findScheduledNotification(t, b, now, old.ID)
			winner := raceNotificationClaims(t, a, b, aJob, bJob)
			if winner.scheduleKey != old.scheduleKey || winner.Fence != old.Fence+1 || winner.Version == old.Version {
				t.Fatalf("first takeover must preserve the old index and advance fencing: %+v", winner)
			}
			if err := b.Finish(ctx, &old, nil, true, nil); !errors.Is(err, storage.ErrLeaseLost) {
				t.Fatalf("stale finish: %v", err)
			}
			if err := a.Checkpoint(ctx, &winner, "checkpoint"); err != nil || winner.scheduleKey != old.scheduleKey {
				t.Fatalf("running checkpoint changed the index: %v", err)
			}
			gate := &notificationFinishGate{Store: b.Store, entered: make(chan struct{}), resume: make(chan struct{})}
			deferred := make(chan error, 1)
			go func(snapshot Job) {
				deferred <- (Queue{Store: gate}).Finish(ctx, &snapshot, nil, true, nil)
			}(winner)
			select {
			case <-gate.entered: // Finish validated the lease but has not committed its CAS.
			case err := <-deferred:
				t.Fatalf("finish did not reach the write barrier: %v", err)
			}
			// Model a crashed worker's deadline passing without sleeping or running a repair sweep.
			winner.LeaseUntil = now.Add(-time.Second)
			if err := a.save(ctx, &winner); err != nil {
				t.Fatal(err)
			}
			if err := a.Store.Close(); err != nil {
				t.Fatal(err)
			}
			restarted := Queue{Store: open()}
			fresh := findScheduledNotification(t, restarted, now, old.ID)
			claim, err := restarted.Claim(ctx, fresh)
			if err != nil || claim.scheduleKey != old.scheduleKey || claim.Fence != winner.Fence+1 || string(claim.Progress) != `"checkpoint"` {
				t.Fatalf("restarted claim: %+v, %v", claim, err)
			}
			close(gate.resume)
			if err := <-deferred; !errors.Is(err, storage.ErrConditionFailed) {
				t.Fatalf("finish CAS succeeded after takeover: %v", err)
			}
			if _, err := b.Store.Head(ctx, claim.scheduleKey); err != nil {
				t.Fatalf("stale finish removed the active index: %v", err)
			}
			if err := restarted.Finish(ctx, &claim, nil, true, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Store.Head(ctx, old.scheduleKey); !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("terminal index remains: %v", err)
			}
			if receipt := mustReadNotification(t, b, old.ID); receipt.State != "done" || receipt.NotificationSchedule != nil {
				t.Fatalf("invalid terminal receipt: %+v", receipt)
			}
		})
	}
}

func notificationRecoveryStore(t *testing.T, backend string) func() storage.Store {
	t.Helper()
	path := t.TempDir()
	return func() storage.Store {
		var store storage.Store
		var err error
		if backend == "filesystem" {
			store, err = filesystem.New(path)
		} else {
			dsn := os.Getenv("REGISTRY_HUB_TEST_NOTIFY_POSTGRES_DSN")
			if dsn == "" {
				t.Skip("set REGISTRY_HUB_TEST_NOTIFY_POSTGRES_DSN to a fresh isolated database")
			}
			store, err = dbstate.Open(t.Context(), backend, dsn, 3)
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
}

func findScheduledNotification(t *testing.T, q Queue, now time.Time, id string) Job {
	t.Helper()
	job, next, err := q.NextNotification(t.Context(), now, &NotificationScan{})
	if err != nil || !next.IsZero() || job.ID != id {
		t.Fatalf("scheduled %q at %v, want %q: %v", job.ID, next, id, err)
	}
	return job
}

func raceNotificationClaims(t *testing.T, a, b Queue, aJob, bJob Job) Job {
	t.Helper()
	type result struct {
		job Job
		err error
	}
	ctx := t.Context()
	start, results := make(chan struct{}), make(chan result, 2)
	claim := func(q Queue, job Job) {
		<-start
		claimed, err := q.Claim(ctx, job)
		results <- result{claimed, err}
	}
	go claim(a, aJob)
	go claim(b, bJob)
	close(start)
	x, y := <-results, <-results
	if y.err == nil {
		x, y = y, x
	}
	if x.err != nil || !errors.Is(y.err, storage.ErrConditionFailed) {
		t.Fatalf("expected one winner and one conflict: %v, %v", x.err, y.err)
	}
	return x.job
}

type notificationFinishGate struct {
	storage.Store
	entered, resume chan struct{}
}

func (s *notificationFinishGate) Put(ctx context.Context, key string, body io.Reader, size int64, options storage.PutOptions) (storage.Entry, error) {
	close(s.entered)
	select {
	case <-s.resume:
		return s.Store.Put(ctx, key, body, size, options)
	case <-ctx.Done():
		return storage.Entry{}, ctx.Err()
	}
}

type unknownNotificationCommitStore struct {
	*filesystem.Store
	nextKey string
}

func (s *unknownNotificationCommitStore) Put(ctx context.Context, key string, data io.Reader, size int64, options storage.PutOptions) (storage.Entry, error) {
	entry, err := s.Store.Put(ctx, key, data, size, options)
	if err == nil && key == s.nextKey {
		s.nextKey = ""
		return storage.Entry{}, storage.ErrUnknownCommit
	}
	return entry, err
}

func TestNotificationScheduleRecoversUnknownCommitsAndMissingGeneration(t *testing.T) {
	ctx := t.Context()
	base, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	key := Key("notify", ID("notify", "unknown"))
	store := &unknownNotificationCommitStore{Store: base, nextKey: key}
	q := Queue{Store: store}
	job, err := q.Enqueue(ctx, "notify", "unknown", nil, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	pending := findScheduledNotification(t, q, time.Now(), job.ID)
	store.nextKey = key
	job, err = q.Claim(ctx, pending)
	if err != nil || job.scheduleKey != pending.scheduleKey {
		t.Fatalf("unknown claim result: %v", err)
	}
	store.nextKey = key
	job.RetryCount = 4
	if err := q.Finish(ctx, &job, nil, false, storage.ErrUnavailable); err != nil {
		t.Fatal(err)
	}
	if job.scheduleKey == pending.scheduleKey || job.State != "retry_wait" {
		t.Fatalf("committed retry did not rotate generation: %+v", job)
	}
	if err := base.Delete(ctx, job.scheduleKey); err != nil {
		t.Fatal(err)
	}
	fresh := mustReadNotification(t, q, job.ID)
	if err := q.RepairNotificationSchedule(ctx, fresh); err != nil || fresh.scheduleKey != job.scheduleKey {
		t.Fatalf("repair did not restore durable generation: %v", err)
	}
	// A delayed repair may reinsert the superseded key. It must not
	// delete the newly repaired generation or hide its backoff deadline.
	if err := q.RepairNotificationSchedule(ctx, pending); err != nil {
		t.Fatal(err)
	}
	if selected, due, err := q.NextNotification(ctx, job.NextAttemptAt.Add(-time.Nanosecond), &NotificationScan{}); err != nil || selected.ID != "" || !due.Equal(job.NextAttemptAt) {
		t.Fatalf("selected %q before %v: %v", selected.ID, due, err)
	}
	selected := findScheduledNotification(t, q, job.NextAttemptAt, job.ID)
	if _, err := q.Claim(ctx, selected); !errors.Is(err, storage.ErrConditionFailed) {
		t.Fatalf("claim bypassed retry backoff: %v", err)
	}
	if _, err := base.Head(ctx, pending.scheduleKey); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("superseded index remains: %v", err)
	}
}
