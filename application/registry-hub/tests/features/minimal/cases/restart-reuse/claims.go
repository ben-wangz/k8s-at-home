package restartreuse

import (
	"context"
	"fmt"
	"maps"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func installWithRetainedClaims(ctx context.Context, env testkit.CaseContext) error {
	args := []string{"upgrade", "--install", env.Release, env.ChartDir,
		"--namespace", env.Namespace, "--values", env.BaseValues, "--values", env.ValuesFile}
	args = append(args, retainedClaimArguments()...)
	args = append(args, "--wait", "--wait-for-jobs", "--timeout", "15m")
	_, err := testkit.Command(ctx, "helm", args...)
	return err
}

func retainedClaimArguments() []string {
	return []string{
		"--set-string", `backend.persistence.annotations.helm\.sh/resource-policy=keep`,
		"--set-string", `registry.storage.filesystem.annotations.helm\.sh/resource-policy=keep`,
	}
}

func retainedClaims(ctx context.Context, env testkit.CaseContext) (map[string]string, error) {
	result := make(map[string]string, 3)
	for _, suffix := range []string{"-state", "-backend", "-registry"} {
		claim, err := testkit.KubectlGetObject(ctx, env.Namespace, "pvc", env.Fullname+suffix)
		if err != nil {
			return nil, err
		}
		if claim.UID == "" || claim.Labels["app.kubernetes.io/instance"] != env.Release ||
			testkit.Map(claim.Metadata["annotations"])["helm.sh/resource-policy"] != "keep" {
			return nil, fmt.Errorf("PVC %s has unexpected ownership or retention", claim.Name)
		}
		result[claim.Name] = claim.UID
	}
	return result, nil
}

func verifyRetainedClaims(ctx context.Context, env testkit.CaseContext, expected map[string]string) error {
	actual, err := retainedClaims(ctx, env)
	if err != nil {
		return err
	}
	if !maps.Equal(actual, expected) {
		return fmt.Errorf("release reinstall changed the retained PVC identities")
	}
	return nil
}
