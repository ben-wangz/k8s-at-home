package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/ben-wangz/registry-hub-tests/features/upstream-auth-transport"
	"github.com/ben-wangz/registry-hub-tests/internal/environment"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func (runtime *Runtime) DispatchPlan(id string, selected []string) (int, bool, error) {
	plan, err := runtime.PlanScenario(id, selected)
	if err != nil {
		return 0, false, err
	}
	index, err := runtime.caseIndexForScenario(id)
	if err != nil {
		return 0, false, err
	}
	return Budget(plan, index), slices.Contains(plan.Requires, testkit.RequiresUpstreamFixture) || slices.Contains(plan.Requires, testkit.RequiresLegacyFixtureBuild), nil
}

func ResolveUpstreamFixture(ctx context.Context) (string, error) {
	return upstreamauthtransport.ResolveProxyImage(ctx)
}

func (runtime *Runtime) PrepareValues(ctx context.Context, scenarioID, id, directory, reference string) (map[string]string, error) {
	scenario, err := runtime.scenario(scenarioID)
	if err != nil {
		return nil, err
	}
	config := filepath.Join(runtime.Environment.AppDir, scenario.ConfigPath)
	if err := validateScenarioConfig(config, scenario); err != nil {
		return nil, err
	}
	image, err := runtime.Environment.UseImageReference(reference)
	if err != nil {
		return nil, err
	}
	release, err := environment.ReleaseName(scenarioID, id)
	if err != nil {
		return nil, err
	}
	basePath, _, _, err := runtime.prepareScenario(ctx, scenario, id, release+"-registry-hub", directory, "", &testkit.RunRecord{ScenarioID: scenario.ID})
	if err != nil {
		return nil, err
	}
	imagePath := filepath.Join(directory, "environment-values.yaml")
	if err := runtime.Environment.WriteValues(imagePath, image); err != nil {
		return nil, err
	}
	values := make(map[string]string, 2)
	for _, path := range []string{basePath, imagePath} {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read prepared values: %w", err)
		}
		values[filepath.Base(path)] = string(data)
	}
	return values, nil
}
