package externalcombinations

import (
	"slices"
	"testing"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func TestResetValuesUpgradeArgsUsesMountedFixture(t *testing.T) {
	environment := testkit.CaseContext{
		Release:    "rh-min-test",
		ChartDir:   "/suite/chart",
		Namespace:  "develop",
		BaseValues: "/suite/chart/values.yaml",
		StateDir:   "/tmp/rh-case-runner-test",
		ValuesFile: "/run/fixture/environment-values.yaml",
	}
	for _, tt := range []struct {
		name     string
		override string
	}{
		{name: "with mode overrides", override: "/tmp/output/values-external.json"},
		{name: "restore defaults"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want := []string{
				"upgrade", "rh-min-test", "/suite/chart", "--namespace", "develop",
				"--reset-values", "--values", "/suite/chart/values.yaml", "--values", "/run/fixture/environment-values.yaml",
			}
			if tt.override != "" {
				want = append(want, "--values", tt.override)
			}
			want = append(want, "--wait", "--wait-for-jobs", "--timeout=5m")
			if got := resetValuesUpgradeArgs(environment, tt.override); !slices.Equal(got, want) {
				t.Fatalf("Helm args = %q, want %q", got, want)
			}
		})
	}
}
