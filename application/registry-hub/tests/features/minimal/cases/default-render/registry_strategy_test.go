package defaultrender

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func TestRegistryDeploymentStrategy(t *testing.T) {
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
	env := testkit.CaseContext{ChartDir: chart, Namespace: "develop", RunID: "strategy-test"}
	for _, test := range []struct {
		name     string
		settings []string
		recreate bool
	}{
		{name: "default PVC", recreate: true},
		{name: "existing PVC", settings: []string{"registry.storage.filesystem.existingClaim=existing-registry"}, recreate: true},
		{name: "emptyDir", settings: []string{"registry.storage.filesystem.enabled=false"}},
		{name: "S3", settings: []string{"registry.storage.type=s3", "registry.storage.s3.bucket=registry-test"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			manifests, err := renderStorage(t.Context(), env, "--set", test.settings...)
			if err != nil {
				t.Fatal(err)
			}
			deployment := manifests["Deployment/"+defaultRenderRelease(env)+"-registry-hub-registry"]
			if deployment == nil {
				t.Fatal("Registry Deployment is missing")
			}
			value, present := testkit.Map(deployment["spec"])["strategy"]
			if !test.recreate {
				if present {
					t.Fatalf("strategy = %#v, want omitted", value)
				}
				return
			}
			strategy := testkit.Map(value)
			if strategy["type"] != "Recreate" {
				t.Fatalf("strategy.type = %#v, want Recreate", strategy["type"])
			}
			if rollingUpdate, present := strategy["rollingUpdate"]; !present || rollingUpdate != nil {
				t.Fatalf("strategy.rollingUpdate = %#v (present=%t), want explicit null", rollingUpdate, present)
			}
		})
	}
}
