package runner

import (
	"context"
	"errors"
	"fmt"
	"github.com/ben-wangz/registry-hub-tests/internal/environment"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
	"github.com/ben-wangz/registry-hub-tests/internal/testpod"
	"path/filepath"
	"slices"
	"time"
)

func (runtime *Runtime) Run(ctx context.Context, options RunOptions) error {
	scenario, err := runtime.scenario(options.Scenario)
	if err != nil {
		return err
	}
	options.Scenario = scenario.ID
	if !options.Reuse || options.Image != "" {
		if _, err := runtime.Environment.UseImageReference(options.Image); err != nil {
			return err
		}
	}
	if options.Reuse && options.ID == "" {
		return fmt.Errorf("--reuse requires an explicit --id")
	}
	id := options.ID
	if id == "" {
		generated, err := testkit.GenerateRunID()
		if err != nil {
			return err
		}
		id = generated
	}
	if err := testkit.ValidateRunID(id); err != nil {
		return err
	}
	fmt.Printf("Run ID: %s\n", id)
	var plan Plan
	if !options.CreateOnly {
		plan, err = runtime.PlanScenario(options.Scenario, options.Selected)
		if err != nil {
			return err
		}
		printPlan(plan)
	}
	preflight, err := runtime.checkPlan(ctx, plan)
	if err != nil {
		return err
	}
	if err := runtime.Prune(ctx, FailedEnvironmentRetention, false, id); err != nil {
		return err
	}
	configPath := filepath.Join(runtime.Environment.AppDir, scenario.ConfigPath)
	configHash, err := hashFile(configPath)
	if err != nil {
		return err
	}
	if err := validateScenarioConfig(configPath, scenario); err != nil {
		return err
	}
	source, err := runtime.Environment.Source(ctx)
	if err != nil {
		return err
	}
	stateDir := scenarioStateDir(runtime.StateRoot, scenario.ID, id)
	lock, err := acquireLocalLock(stateDir)
	if err != nil {
		return err
	}
	defer releaseLocalLock(lock)
	report, registration, registrationUID, owner, err := runtime.openRun(ctx, options, scenario, id, stateDir, plan, preflight, configHash, source)
	if err != nil {
		return err
	}
	leaseContext, leaseErrors, stopLease := runtime.startLease(ctx, id, owner)
	defer stopLease()
	reservationPresent := true
	defer func() {
		if !reservationPresent {
			return
		}
		releaseContext, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = runtime.Environment.ReleaseLease(releaseContext, id, owner)
	}()
	preserve := func(cause error, state string) error {
		stopLease()
		return runtime.preserveRunFailure(cause, state, stateDir, registration, registrationUID, &report)
	}
	if preflight.UpstreamFixtureImage != "" {
		if report.UpstreamFixtureImage != "" && report.UpstreamFixtureImage != preflight.UpstreamFixtureImage {
			return preserve(fmt.Errorf("upstream fixture digest changed for run ID %s; use a new ID", id), "failed")
		}
		report.UpstreamFixtureImage = preflight.UpstreamFixtureImage
	}
	expectedFixtureHash := report.ScenarioFixtureSHA256
	if expectedFixtureHash == "" {
		expectedFixtureHash = registration.ScenarioFixtureSHA256
	}
	scenarioValues, fixtureHash, valuesHash, err := runtime.prepareScenario(leaseContext, scenario, id, report.Fullname, stateDir, expectedFixtureHash, &report)
	if err != nil {
		return preserve(err, stateForError(leaseContext, err))
	}
	if report.ScenarioFixtureSHA256 != "" && report.ScenarioFixtureSHA256 != fixtureHash ||
		registration.ScenarioFixtureSHA256 != "" && registration.ScenarioFixtureSHA256 != fixtureHash {
		return preserve(fmt.Errorf("scenario fixture changed for run ID %s", id), "failed")
	}
	if report.ScenarioValuesSHA256 != "" && report.ScenarioValuesSHA256 != valuesHash ||
		registration.ScenarioValuesSHA256 != "" && registration.ScenarioValuesSHA256 != valuesHash {
		return preserve(fmt.Errorf("scenario values changed for run ID %s", id), "failed")
	}
	report.ScenarioFixtureSHA256 = fixtureHash
	report.ScenarioValuesSHA256 = valuesHash
	registration.ScenarioFixtureSHA256 = fixtureHash
	registration.ScenarioValuesSHA256 = valuesHash
	if err := saveRecord(stateDir, report); err != nil {
		return preserve(err, "failed")
	}
	if err := runtime.Environment.UpdateRegistration(leaseContext, registration); err != nil {
		return preserve(err, "failed")
	}
	if err := runtime.prepareEnvironment(leaseContext, leaseErrors, scenarioValues, stateDir, source, options.Image, &report, &registration); err != nil {
		err = errors.Join(err, checkLease(leaseContext, leaseErrors))
		return preserve(err, stateForError(leaseContext, err))
	}
	if err := copyFile(configPath, filepath.Join(stateDir, "config.yaml")); err != nil {
		return preserve(err, "failed")
	}
	if options.CreateOnly {
		report.State = "environment-ready"
		if err := saveRecord(stateDir, report); err != nil {
			return preserve(err, "failed")
		}
		registration.State = "environment-ready"
		if err := runtime.Environment.UpdateRegistration(leaseContext, registration); err != nil {
			return preserve(err, "failed")
		}
		fmt.Printf("Environment %s is ready in namespace %s.\n", id, environment.Namespace)
		return nil
	}
	caseContext, contextPath, err := runtime.makeCaseContext(leaseContext, scenario, id, stateDir, &report, preflight)
	if err != nil {
		return preserve(err, "failed")
	}
	helpers := slices.Contains(plan.Requires, testkit.RequiresContainerClient) || slices.Contains(plan.Requires, testkit.RequiresPodCallback)
	if helpers && options.Reuse {
		if err := runtime.cleanupTestHelpers(ctx, caseContext, owner); err != nil {
			return preserve(err, "cleanup_failed")
		}
	}
	report.State = "running"
	report.Attempt++
	report.ExplicitCases = plan.Explicit
	report.Plan = plan.Order
	report.Cases = make(map[string]testkit.CaseResult, len(plan.Order))
	caseIndex, err := runtime.caseIndexForScenario(options.Scenario)
	if err != nil {
		return preserve(err, "failed")
	}
	for _, caseID := range plan.Order {
		report.Cases[caseID] = testkit.CaseResult{
			Status: "not-run", Requirements: append([]string(nil), caseIndex[caseID].Definition.Requirements...),
		}
	}
	if err := saveRecord(stateDir, report); err != nil {
		return preserve(err, "failed")
	}
	registration.State = "running"
	if err := runtime.Environment.UpdateRegistration(leaseContext, registration); err != nil {
		return preserve(err, "failed")
	}
	failedCase, runErr := runtime.executeCases(leaseContext, leaseErrors, stateDir, contextPath, caseContext, caseIndex, plan, &report, runCaseProcess)
	if helpers {
		cleanupErr := runtime.cleanupTestHelpers(ctx, caseContext, owner)
		if cleanupErr != nil && runErr == nil {
			return preserve(cleanupErr, "cleanup_failed")
		}
		runErr = errors.Join(runErr, cleanupErr)
	}
	if runErr != nil {
		applyRemainingStates(report.Cases, plan.Order, caseIndex, failedCase, runErr)
		return preserve(runErr, stateForError(leaseContext, runErr))
	}
	if err := runtime.cleanup(leaseContext, id, stateDir, registration, registrationUID, &report); err != nil {
		return preserve(err, "cleanup_failed")
	}
	reservationPresent = false
	report.State = "passed"
	report.Failure = ""
	now := time.Now().UTC()
	report.FinishedAt = &now
	if err := saveRecord(stateDir, report); err != nil {
		return err
	}
	printSummary(report)
	return nil
}

func (runtime *Runtime) cleanupTestHelpers(ctx context.Context, env testkit.CaseContext, owner string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
	defer cancel()
	if err := runtime.Environment.RenewLease(cleanupCtx, env.RunID, owner); err != nil {
		return fmt.Errorf("verify run ownership before deleting test helpers: %w", err)
	}
	return (testpod.Cluster{Env: env}).Cleanup(cleanupCtx)
}
