package storageemptydir

import (
	"context"
	"embed"
	"fmt"
	"net/http"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases/support"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

//go:embed case.json
var metadata embed.FS

func New() (testkit.Case, error) {
	definition, raw, err := testkit.LoadDefinition(metadata, "feature-storage-emptydir")
	return testkit.Case{Definition: definition, Raw: raw, Run: Run}, err
}

func Run(ctx context.Context, env testkit.CaseContext) error {
	for _, workload := range []struct {
		name      string
		container string
		volumes   []string
	}{
		{env.Fullname + "-registry", "registry", []string{"registry-data"}},
		{env.Fullname, "backend", []string{"backend-data", "state-db"}},
	} {
		deployment, err := testkit.KubectlGet(ctx, env.Namespace, "deployment", workload.name)
		if err != nil {
			return err
		}
		spec := support.PodSpec(deployment)
		container := support.NamedItem(spec["containers"], workload.container)
		for _, name := range workload.volumes {
			volume := support.NamedItem(spec["volumes"], name)
			mount := support.NamedItem(container["volumeMounts"], name)
			if volume["emptyDir"] == nil || mount["mountPath"] == nil {
				return fmt.Errorf("deployment %s does not mount emptyDir volume %s", workload.name, name)
			}
		}
		if err := testkit.RestartDeployment(ctx, env.Namespace, workload.name); err != nil {
			return err
		}
	}
	claims, err := testkit.KubectlList(ctx, env.Namespace, "get", "pvc", "-l", "app.kubernetes.io/instance="+env.Release)
	if err != nil {
		return err
	}
	if len(claims) != 0 {
		return fmt.Errorf("ephemeral release owns %d PVCs", len(claims))
	}
	if err := support.WaitStorageHTTPStatus(ctx, env.AdminURL+"/readyz", http.StatusOK); err != nil {
		return err
	}
	if err := support.WaitStorageHTTPStatus(ctx, env.ClientURL+"/v2/", http.StatusOK); err != nil {
		return err
	}
	return support.WriteResult(env, map[string]any{"persistentVolumeClaims": 0, "storage": "emptyDir", "restarted": true})
}
