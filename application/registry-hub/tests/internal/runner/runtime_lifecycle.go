package runner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/environment"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func (runtime *Runtime) cleanup(ctx context.Context, id, stateDir string, registration environment.Registration, registrationUID string, report *testkit.RunRecord) error {
	report.State = "cleaning"
	if err := saveRecord(stateDir, *report); err != nil {
		return err
	}
	registration.State = "cleaning"
	if err := runtime.Environment.UpdateRegistration(ctx, registration); err != nil {
		return err
	}
	pvcs, generated, err := runtime.Environment.OwnedResources(ctx, registration.ID, registration.Release, registration.Fullname)
	if err != nil {
		return err
	}
	report.Resources = append(report.Resources, pvcs...)
	report.Resources = append(report.Resources, generated...)
	if err := saveRecord(stateDir, *report); err != nil {
		return err
	}
	removed, err := runtime.Environment.Destroy(ctx, registration, registrationUID)
	if err != nil {
		return err
	}
	report.Resources = removed
	return nil
}

func (runtime *Runtime) startLease(parent context.Context, id, owner string) (context.Context, <-chan error, func()) {
	ctx, cancel := context.WithCancel(parent)
	errorsChannel := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				renewContext, renewCancel := context.WithTimeout(ctx, environment.RunnerLeaseDuration/3)
				err := runtime.Environment.RenewLease(renewContext, id, owner)
				renewCancel()
				if err != nil {
					errorsChannel <- fmt.Errorf("test ID lease renewal failed: %w", err)
					cancel()
					return
				}
			}
		}
	}()
	return ctx, errorsChannel, func() {
		cancel()
		<-done
	}
}

func checkLease(ctx context.Context, leaseErrors <-chan error) error {
	select {
	case err := <-leaseErrors:
		return err
	default:
		return ctx.Err()
	}
}

func stateForError(ctx context.Context, err error) string {
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return "interrupted"
	}
	return "failed"
}
