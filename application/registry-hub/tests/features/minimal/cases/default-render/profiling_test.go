package defaultrender

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
	"gopkg.in/yaml.v3"
)

const profilingValues = "backend.diagnostics.profiling"

func profilingChart(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("Helm is required to render the chart")
	}
	chart := filepath.Join("..", "..", "..", "..", "..", "chart")
	for _, dependency := range []string{"common", "postgresql"} {
		matches, err := filepath.Glob(filepath.Join(chart, "charts", dependency+"*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) == 0 {
			t.Skipf("stage the chart dependencies with helm dependency build (%s missing)", dependency)
		}
	}
	return chart
}

func TestBackendProfilingValues(t *testing.T) {
	env := testkit.CaseContext{ChartDir: profilingChart(t), Namespace: "develop", RunID: "profiling-test"}
	const values = profilingValues + "."
	for _, test := range []struct {
		name     string
		settings []string
		enabled  string
		duration string
	}{
		{"default", nil, "false", "10"},
		{"legacy diagnostics", []string{"backend.diagnostics.ordinaryEventFlushSeconds=45"}, "false", "10"},
		{"enabled", []string{values + "enabled=true"}, "true", "10"},
		{"minimum", []string{values + "enabled=true", values + "durationSeconds=1"}, "true", "1"},
		{"maximum", []string{values + "enabled=true", values + "durationSeconds=30"}, "true", "30"},
	} {
		t.Run(test.name, func(t *testing.T) {
			rendered, err := renderWithNumericSettings(t.Context(), env, test.settings...)
			if err != nil {
				t.Fatal(err)
			}
			assertProfilingEnvironment(t, rendered, test.enabled, test.duration)
		})
	}
	for _, setting := range []string{profilingValues + "=[]", values + `enabled="true"`, values + "durationSeconds=0", values + "durationSeconds=31", values + "durationSeconds=1.5", values + `durationSeconds="10"`} {
		t.Run(setting, func(t *testing.T) {
			key, _, _ := strings.Cut(setting, "=")
			if _, err := renderWithNumericSettings(t.Context(), env, setting); err == nil || !strings.Contains(err.Error(), key+" must be") {
				t.Fatalf("render returned %v, want a validation error for %s", err, key)
			}
		})
	}
	for _, key := range []string{profilingValues, values + "enabled", values + "durationSeconds"} {
		t.Run(key+" unset", func(t *testing.T) {
			rendered, err := renderWithNumericSettings(t.Context(), env, key+"=null")
			if err != nil {
				t.Fatal(err)
			}
			assertProfilingEnvironment(t, rendered, "false", "10")
		})
	}
}

func TestBackendProfilingReuseValues(t *testing.T) {
	chart := chartWithReusedProfilingValues(t)
	for _, tc := range []struct{ name, override, enabled, duration, invalidKey string }{
		{name: "missing profiling", enabled: "false", duration: "10"},
		{name: "only enabled", override: ".enabled=true", enabled: "true", duration: "10"},
		{name: "only duration", override: ".durationSeconds=20", enabled: "false", duration: "20"},
		{name: "invalid object", override: "=false", invalidKey: profilingValues},
		{name: "invalid enabled", override: `.enabled="false"`, invalidKey: profilingValues + ".enabled"},
		{name: "invalid duration", override: ".durationSeconds=0", invalidKey: profilingValues + ".durationSeconds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"template", "profiling-test", chart, "--is-upgrade", "--namespace", "develop"}
			if tc.override != "" {
				args = append(args, "--set-json", profilingValues+tc.override)
			}
			result, err := testkit.Command(t.Context(), "helm", args...)
			if tc.invalidKey != "" {
				if err == nil || !strings.Contains(err.Error(), tc.invalidKey+" must be") {
					t.Fatalf("render returned %v, want a validation error for %s", err, tc.invalidKey)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assertProfilingEnvironment(t, result.Stdout, tc.enabled, tc.duration)
			if got, ok := renderedEnvironmentValue(string(result.Stdout), "REGISTRY_HUB_DIAGNOSTIC_EVENT_FLUSH_SECONDS"); !ok || got != "45" {
				t.Fatalf("reused diagnostic setting = %q (present=%t), want 45", got, ok)
			}
		})
	}
}

func chartWithReusedProfilingValues(t *testing.T) string {
	t.Helper()
	chart := filepath.Join(t.TempDir(), "registry-hub")
	if err := os.CopyFS(chart, os.DirFS(profilingChart(t))); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(chart, "values.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(data, &values); err != nil {
		t.Fatal(err)
	}
	// --reuse-values replaces the new chart defaults with coalesced values from the old release.
	// Recreate that input by removing the new default block and applying an old user setting.
	diagnostics := values["backend"].(map[string]any)["diagnostics"].(map[string]any)
	delete(diagnostics, "profiling")
	diagnostics["ordinaryEventFlushSeconds"] = 45
	data, err = yaml.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return chart
}

func assertProfilingEnvironment(t *testing.T, rendered []byte, enabled, duration string) {
	t.Helper()
	for name, want := range map[string]string{
		"REGISTRY_HUB_DIAGNOSTIC_PROFILING_ENABLED":          enabled,
		"REGISTRY_HUB_DIAGNOSTIC_PROFILING_DURATION_SECONDS": duration,
	} {
		if got, found := renderedEnvironmentValue(string(rendered), name); !found || got != want {
			t.Fatalf("rendered %s = %q (present=%t), want %q", name, got, found, want)
		}
	}
}
