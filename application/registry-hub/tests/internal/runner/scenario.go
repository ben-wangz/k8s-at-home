package runner

import (
	"fmt"
	"path/filepath"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

type ScenarioDefinition struct {
	ID                string
	ConfigPath        string
	CaseIDs           []string
	ClientAuthCatalog bool
	UpstreamAuth      bool
	BackendS3         bool
	RegistryS3        bool
	StorageRedirect   bool
	HistoryAdmin      bool
}

func scenarioRegistry() map[string]ScenarioDefinition {
	return map[string]ScenarioDefinition{
		"feature-minimal": {
			ID: "feature-minimal", ConfigPath: "tests/features/minimal/config.yaml",
			CaseIDs: []string{
				"admin-api", "admin-auth", "artifact-persistence", "artifact-roundtrip", "blob-mount", "blob-read",
				"blob-upload", "client-interop", "default-limits", "default-render", "delete-semantics",
				"dependency-failure", "external-combinations", "initialization-secrets", "initializer-faults",
				"image-inventory",
				"installation", "manifest-validation", "observability", "podman-upstream-pull", "rbac-boundary", "referrers-lifecycle",
				"referrers-migration", "referrers-read", "registry-protocol", "registry-roundtrip", "restart-reuse",
				"routing-paths", "security-defaults", "startup-wait", "tag-publication", "tags-pagination", "upstream-mirror", "upstream-resume",
			},
		},
		"feature-quota-convergence": {
			ID: "feature-quota-convergence", ConfigPath: "tests/features/quota-convergence/config.yaml",
			CaseIDs: []string{"default-render", "installation", "quota-convergence"},
		},
		"feature-large-layer": {
			ID: "feature-large-layer", ConfigPath: "tests/features/large-layer/config.yaml",
			CaseIDs: []string{"default-render", "installation", "large-layer-performance"},
		},
		"feature-large-layer-s3": {
			ID: "feature-large-layer-s3", ConfigPath: "tests/features/large-layer-s3/config.yaml", BackendS3: true,
			CaseIDs: []string{"default-render", "installation", "large-layer-performance"},
		},
		"feature-client-auth-catalog": {
			ID: "feature-client-auth-catalog", ConfigPath: "tests/features/client-auth-catalog/config.yaml",
			CaseIDs: []string{"feature-client-auth-catalog"}, ClientAuthCatalog: true,
		},
		"feature-upstream-auth-transport": {
			ID: "feature-upstream-auth-transport", ConfigPath: "tests/features/upstream-auth-transport/config.yaml",
			CaseIDs: []string{"feature-upstream-auth-transport"}, UpstreamAuth: true,
		},
		"feature-backend-s3": {
			ID: "feature-backend-s3", ConfigPath: "tests/features/backend-s3/config.yaml",
			CaseIDs: []string{"default-render", "installation", "upstream-persistence-fixture", "feature-backend-s3", "image-inventory", "registry-roundtrip", "admin-auth", "initialization-secrets"}, BackendS3: true,
		},
		"feature-state-postgres": {
			ID: "feature-state-postgres", ConfigPath: "tests/features/state-postgres/config.yaml",
			CaseIDs: []string{"default-render", "installation", "upstream-persistence-fixture", "feature-state-postgres"},
		},
		"feature-idle-write-budget": {
			ID: "feature-idle-write-budget", ConfigPath: "tests/features/idle-write-budget/config.yaml", BackendS3: true,
			CaseIDs: []string{"feature-idle-write-budget", "feature-queue-lease-failover"},
		},
		"feature-diagnostic-event-archive": {
			ID: "feature-diagnostic-event-archive", ConfigPath: "tests/features/diagnostic-event-archive/config.yaml", BackendS3: true,
			CaseIDs: []string{"feature-diagnostic-event-archive"},
		},
		"feature-storage-emptydir": {
			ID: "feature-storage-emptydir", ConfigPath: "tests/features/storage-emptydir/config.yaml",
			CaseIDs: []string{"default-render", "installation", "feature-storage-emptydir"},
		},
		"feature-upstream-latency": {
			ID: "feature-upstream-latency", ConfigPath: "tests/features/upstream-latency/config.yaml",
			CaseIDs: []string{"default-render", "installation", "upstream-persistence-fixture", "upstream-discovery-latency", "image-inventory", "registry-roundtrip", "admin-auth", "initialization-secrets"},
		},
		"feature-upstream-latency-s3": {
			ID: "feature-upstream-latency-s3", ConfigPath: "tests/features/upstream-latency-s3/config.yaml", BackendS3: true,
			CaseIDs: []string{"default-render", "installation", "upstream-persistence-fixture", "upstream-discovery-latency", "image-inventory", "registry-roundtrip", "admin-auth", "initialization-secrets"},
		},
		"feature-upstream-matrix-s3": {
			ID: "feature-upstream-matrix-s3", ConfigPath: "tests/features/upstream-matrix-s3/config.yaml", BackendS3: true,
			CaseIDs: []string{"default-render", "installation", "upstream-mirror", "image-inventory", "registry-roundtrip", "admin-auth", "initialization-secrets"},
		},
		"feature-diagnostics": {
			ID: "feature-diagnostics", ConfigPath: "tests/features/diagnostics/config.yaml",
			CaseIDs: []string{"default-render", "installation", "admin-auth", "initialization-secrets", "registry-roundtrip", "image-inventory", "upstream-mirror", "feature-diagnostics"},
		},
		"feature-diagnostics-s3": {
			ID: "feature-diagnostics-s3", ConfigPath: "tests/features/diagnostics-s3/config.yaml",
			CaseIDs: []string{"default-render", "installation", "admin-auth", "initialization-secrets", "registry-roundtrip", "image-inventory", "upstream-mirror", "feature-diagnostics"}, BackendS3: true,
		},
		"feature-history-retention": {
			ID: "feature-history-retention", ConfigPath: "tests/features/history-retention/config.yaml",
			CaseIDs: []string{"feature-history-retention"}, HistoryAdmin: true,
		},
		"feature-registry-s3": {
			ID: "feature-registry-s3", ConfigPath: "tests/features/registry-s3/config.yaml",
			CaseIDs: []string{"default-render", "installation", "upstream-mirror", "feature-registry-s3", "image-inventory", "registry-roundtrip", "admin-auth", "initialization-secrets"}, RegistryS3: true,
		},
		"feature-storage-redirect": {
			ID: "feature-storage-redirect", ConfigPath: "tests/features/storage-redirect/config.yaml",
			CaseIDs: []string{"default-render", "installation", "feature-storage-redirect"}, StorageRedirect: true,
		},
		"feature-referrers-fallback": {
			ID: "feature-referrers-fallback", ConfigPath: "tests/features/referrers-fallback/config.yaml",
			CaseIDs: []string{"default-render", "installation", "client-interop", "feature-referrers-fallback"},
		},
		"feature-gc": {
			ID: "feature-gc", ConfigPath: "tests/features/gc/config.yaml",
			CaseIDs: []string{"default-render", "installation", "feature-gc"}, ClientAuthCatalog: true,
		},
	}
}

func (runtime *Runtime) scenario(id string) (ScenarioDefinition, error) {
	if id == "" {
		id = "feature-minimal"
	}
	scenario, exists := runtime.Scenarios[id]
	if !exists {
		return ScenarioDefinition{}, fmt.Errorf("unknown scenario %q", id)
	}
	return scenario, nil
}

func (runtime *Runtime) CasesForScenario(id string) ([]testkit.Case, error) {
	scenario, err := runtime.scenario(id)
	if err != nil {
		return nil, err
	}
	result := make([]testkit.Case, 0, len(scenario.CaseIDs))
	for _, caseID := range scenario.CaseIDs {
		item, exists := runtime.Cases[caseID]
		if !exists {
			return nil, fmt.Errorf("scenario %s references unknown case %s", scenario.ID, caseID)
		}
		result = append(result, item)
	}
	return filterRunAfterOutsideScenario(result), nil
}

func (runtime *Runtime) PlanScenario(scenarioID string, selected []string) (Plan, error) {
	registered, err := runtime.CasesForScenario(scenarioID)
	if err != nil {
		return Plan{}, err
	}
	indexed, err := testkit.ValidateCases(registered)
	if err != nil {
		return Plan{}, err
	}
	return BuildPlan(indexed, selected)
}

func filterRunAfterOutsideScenario(cases []testkit.Case) []testkit.Case {
	available := make(map[string]struct{}, len(cases))
	for _, item := range cases {
		available[item.Definition.ID] = struct{}{}
	}
	result := make([]testkit.Case, len(cases))
	for index, item := range cases {
		item.Definition.RunAfter = make([]string, 0, len(item.Definition.RunAfter))
		for _, predecessor := range cases[index].Definition.RunAfter {
			if _, exists := available[predecessor]; exists {
				item.Definition.RunAfter = append(item.Definition.RunAfter, predecessor)
			}
		}
		result[index] = item
	}
	return result
}

func scenarioStateDir(stateRoot, scenarioID, id string) string {
	return filepath.Join(stateRoot, scenarioID, id)
}
