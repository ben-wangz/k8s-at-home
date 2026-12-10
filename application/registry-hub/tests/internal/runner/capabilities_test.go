package runner

import (
	"slices"
	"testing"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func TestScenarioRequirementsFollowCaseMetadata(t *testing.T) {
	definitions, err := cases.Registry()
	if err != nil {
		t.Fatal(err)
	}
	registered, err := testkit.ValidateCases(definitions)
	if err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{Cases: registered, Scenarios: scenarioRegistry()}
	for _, tc := range []struct {
		scenario, id                     string
		client, callback, fixture, state bool
	}{
		{scenario: "feature-minimal", id: "upstream-resume", client: true, fixture: true},
		{scenario: "feature-minimal", id: "podman-upstream-pull", client: true, fixture: true},
		{scenario: "feature-minimal", id: "initializer-faults", callback: true},
		{scenario: "feature-minimal", id: "upstream-mirror", fixture: true},
		{scenario: "feature-state-postgres", id: "upstream-persistence-fixture", fixture: true},
		{scenario: "feature-large-layer", id: "large-layer-performance", fixture: true},
		{scenario: "feature-gc", id: "feature-gc", client: true, fixture: true},
		{scenario: "feature-upstream-auth-transport", id: "feature-upstream-auth-transport", fixture: true},
		{scenario: "feature-history-retention", id: "feature-history-retention", state: true},
		{scenario: "feature-quota-convergence", id: "quota-convergence", fixture: true, state: true},
	} {
		t.Run(tc.id, func(t *testing.T) {
			plan, err := runtime.PlanScenario(tc.scenario, []string{tc.id})
			if err != nil {
				t.Fatal(err)
			}
			for capability, want := range map[testkit.Capability]bool{testkit.RequiresContainerClient: tc.client, testkit.RequiresPodCallback: tc.callback, testkit.RequiresUpstreamFixture: tc.fixture, testkit.RequiresStateFixtureImage: tc.state} {
				if got := slices.Contains(plan.Requires, capability); got != want {
					t.Errorf("requires %s = %t, want %t (plan %v)", capability, got, want, plan.Order)
				}
			}
		})
	}
}
