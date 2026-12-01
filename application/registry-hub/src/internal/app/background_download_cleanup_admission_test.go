package app

import (
	"context"
	"errors"
	"registry-hub/internal/scheduler"
	"testing"
	"time"
)

func TestDownloadCleanupReleasesSharedTurnDuringPayloadVerification(t *testing.T) {
	f := newDownloadAttemptFixture(t, 16)
	f.claim(t)
	s := f.service
	s.backgroundScheduler = scheduler.New(2, 1, false)
	s.solidificationSlots = make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	verifyStarted, continueVerify := make(chan struct{}), make(chan struct{})
	f.store.beforeOpen = func(ctx context.Context) error {
		close(verifyStarted)
		select {
		case <-continueVerify:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.store.beforeDelete = func(context.Context) error {
		if s.backgroundScheduler.Status(scheduler.Cleanup).Running != 1 {
			return errors.New("download deleted a chunk without a cleanup permit")
		}
		return nil
	}
	unit, finish, ok := s.beginQueueUnit(ctx, "download_cleanup")
	if !ok {
		t.Fatal("download cleanup was not admitted")
	}
	done := make(chan error, 1)
	go func() {
		_, completed, err := s.cleanupDownloadStep(unit, &f.job)
		finish()
		if err == nil && !completed {
			err = errors.New("download cleanup stayed pending")
		}
		done <- err
	}()
	select {
	case <-verifyStarted:
	case <-ctx.Done():
		t.Fatal("payload verification did not start")
	}
	if s.backgroundScheduler.Status(scheduler.Cleanup).Running != 0 || len(s.solidificationSlots) != 1 {
		t.Fatal("payload verification did not release only its shared turn")
	}
	release, ok := s.backgroundKindBudget(ctx, "receipt_cleanup")
	if !ok {
		t.Fatal("receipt cleanup was blocked by payload verification")
	}
	close(continueVerify)
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s.backgroundScheduler.Status(scheduler.Cleanup).Running != 0 || len(s.solidificationSlots) != 0 {
		t.Fatal("download cleanup leaked capacity")
	}
	f.assertReleased(t)
}
