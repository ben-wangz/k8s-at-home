package runner

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	upstreamauthtransport "github.com/ben-wangz/registry-hub-tests/features/upstream-auth-transport"
	"github.com/ben-wangz/registry-hub-tests/internal/environment"
	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func (runtime *Runtime) ExecutePrepared(ctx context.Context, report *testkit.RunRecord, selected []string, fixtureDirectory, fixtureImage, stateFixtureImage string) error {
	scenario, err := runtime.scenario(report.ScenarioID)
	if err != nil {
		return err
	}
	plan, err := runtime.PlanScenario(scenario.ID, selected)
	if err != nil {
		return err
	}
	index, err := runtime.caseIndexForScenario(scenario.ID)
	if err != nil {
		return err
	}
	stateDir := scenarioStateDir(runtime.StateRoot, scenario.ID, report.ID)
	if err := testkit.EnsurePrivateDir(stateDir); err != nil {
		return err
	}
	report.Release, err = environment.ReleaseName(scenario.ID, report.ID)
	if err != nil {
		return err
	}
	report.Fullname = report.Release + "-registry-hub"
	report.ValuesFile = filepath.Join(fixtureDirectory, "environment-values.yaml")
	report.ExplicitCases = plan.Explicit
	report.Plan = plan.Order
	report.Attempt = 1
	for _, id := range plan.Order {
		report.Cases[id] = testkit.CaseResult{Status: "not-run", Requirements: index[id].Definition.Requirements}
	}
	image, err := runtime.Environment.UseImageReference(report.ImageReference)
	if err != nil {
		return err
	}
	report.ImageDigest = image.Digest
	for _, capability := range plan.Requires {
		switch capability {
		case testkit.RequiresContainerClient, testkit.RequiresPodCallback:
		case testkit.RequiresUpstreamFixture:
			if fixtureImage == "" {
				fixtureImage, err = upstreamauthtransport.ResolveProxyImage(ctx)
				if err != nil {
					return fmt.Errorf("environment: resolve source-matched upstream fixture: %w", err)
				}
			}
			if handoff.ImageDigest(fixtureImage) == "" {
				return fmt.Errorf("environment: upstream fixture image is not pinned by SHA-256")
			}
		case testkit.RequiresStateFixtureImage:
			if handoff.ImageDigest(stateFixtureImage) == "" {
				return fmt.Errorf("environment: provide --state-fixture-image pinned by SHA-256")
			}
		}
	}
	report.UpstreamFixtureImage = fixtureImage
	shared := testkit.CaseContext{
		RunID: report.ID, ScenarioID: scenario.ID, Namespace: environment.Namespace, Release: report.Release,
		Fullname: report.Fullname, KubeContext: handoff.Context, StateDir: stateDir, ChartDir: runtime.Environment.ChartDir,
		BaseValues: filepath.Join(fixtureDirectory, "scenario-values.yaml"), ValuesFile: report.ValuesFile,
		ImageReference: image.Reference, ImageDigest: image.Digest, UpstreamFixtureImage: fixtureImage, StateFixtureImage: stateFixtureImage,
	}
	budget := time.Duration(Budget(plan, index)) * time.Second
	caseContext, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	failed, runErr := runtime.executeCases(caseContext, nil, stateDir, filepath.Join(stateDir, "context.json"), shared, index, plan, report, runCaseProcess)
	if runErr != nil {
		applyRemainingStates(report.Cases, plan.Order, index, failed, runErr)
	}
	return runErr
}

func Budget(plan Plan, index map[string]testkit.Case) int {
	budget := 0
	for _, id := range plan.Order {
		budget += index[id].Definition.TimeoutSeconds + 10
	}
	return budget
}
