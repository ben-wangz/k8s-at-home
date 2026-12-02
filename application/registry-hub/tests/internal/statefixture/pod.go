package statefixture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func Run(ctx context.Context, env testkit.CaseContext, image, action, value string) (runErr error) {
	if env.Namespace != "develop" {
		return fmt.Errorf("state fixture requires the isolated test namespace")
	}
	deployment, err := testkit.KubectlGetObject(ctx, env.Namespace, "deployment", env.Fullname)
	if err != nil {
		return err
	}
	node, claim, err := stateVolume(ctx, env, deployment)
	if err != nil {
		return err
	}
	name := env.Release + "-external-state-" + action
	podSpec := testkit.Map(testkit.Map(testkit.Map(deployment.Raw["spec"])["template"])["spec"])
	manifest := map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{
			"name": name, "namespace": env.Namespace,
			"labels": map[string]string{
				"app.kubernetes.io/instance": env.Release, "registry-hub.io/test-id": env.RunID,
				"registry-hub.io/instance": env.Fullname, "registry-hub.io/managed-by": "registry-hub-test-fixture",
			},
		},
		"spec": map[string]any{
			"automountServiceAccountToken": false, "restartPolicy": "Never", "activeDeadlineSeconds": 120,
			"nodeName": node, "securityContext": podSpec["securityContext"],
			"containers": []map[string]any{{
				"name": "state-fixture", "image": image, "args": []string{action, value},
				"securityContext": map[string]any{
					"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
					"capabilities": map[string]any{"drop": []string{"ALL"}},
				},
				"volumeMounts": []map[string]any{{"name": "state-db", "mountPath": "/var/lib/registry-hub-state"}},
			}},
			"volumes": []map[string]any{{"name": "state-db", "persistentVolumeClaim": map[string]string{"claimName": claim}}},
		},
	}
	content, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if _, err := testkit.CommandInput(ctx, content, "kubectl", "create", "-f", "-"); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, err := testkit.Command(cleanup, "kubectl", "-n", env.Namespace, "delete", "pod", name, "--ignore-not-found", "--timeout=25s")
		runErr = errors.Join(runErr, err)
	}()
	wait, cancel := context.WithTimeout(ctx, 130*time.Second)
	defer cancel()
	err = waitForFixture(wait, env.Namespace, name)
	if err != nil {
		logContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		logs, _ := testkit.Command(logContext, "kubectl", "-n", env.Namespace, "logs", name, "--tail=20")
		return fmt.Errorf("state fixture %s: %w: %s", action, err, logs.Stdout)
	}
	return nil
}

func stateVolume(ctx context.Context, env testkit.CaseContext, deployment testkit.Object) (string, string, error) {
	if deployment.UID == "" || deployment.Labels["app.kubernetes.io/instance"] != env.Release {
		return "", "", fmt.Errorf("state fixture requires its owned backend")
	}
	spec := testkit.Map(deployment.Raw["spec"])
	match := testkit.Map(testkit.Map(spec["selector"])["matchLabels"])
	if testkit.String(match["app.kubernetes.io/instance"]) != env.Release || testkit.String(match["app.kubernetes.io/component"]) != "backend" {
		return "", "", fmt.Errorf("backend pod selector is missing its release and component")
	}
	pods, err := testkit.KubectlList(ctx, env.Namespace, "get", "pods", "-l", "app.kubernetes.io/instance="+env.Release+",app.kubernetes.io/component=backend")
	if err != nil || len(pods) != 1 {
		return "", "", fmt.Errorf("find isolated backend pod: count=%d error=%v", len(pods), err)
	}
	podSpec := testkit.Map(pods[0].Raw["spec"])
	node := testkit.String(podSpec["nodeName"])
	claim := env.Fullname + "-state"
	for _, raw := range testkit.Slice(podSpec["volumes"]) {
		volume := testkit.Map(raw)
		if node != "" && volume["name"] == "state-db" && testkit.Map(volume["persistentVolumeClaim"])["claimName"] == claim {
			pvc, err := testkit.KubectlGetObject(ctx, env.Namespace, "pvc", claim)
			if err != nil {
				return "", "", err
			}
			if pvc.UID != "" && pvc.Labels["app.kubernetes.io/instance"] == env.Release {
				return node, claim, nil
			}
		}
	}
	return "", "", fmt.Errorf("backend Pod has no owned SQLite PVC on a scheduled node")
}

func waitForFixture(ctx context.Context, namespace, name string) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		object, err := testkit.KubectlGet(ctx, namespace, "pod", name)
		if err != nil {
			return err
		}
		status := testkit.Map(object["status"])
		switch status["phase"] {
		case "Succeeded":
			return nil
		case "Failed":
			return fmt.Errorf("Pod failed: %s", strings.TrimSpace(testkit.String(status["reason"])+" "+testkit.String(status["message"])))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for Pod: %w (%v)", ctx.Err(), status)
		case <-ticker.C:
		}
	}
}
