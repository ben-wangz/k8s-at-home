package main

import (
	"context"
	"fmt"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/environment"
	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

const releaseLabel = "app.kubernetes.io/instance"
const testIDLabel = "registry-hub.io/test-id"
const fixtureManagerLabel = "registry-hub.io/managed-by"
const fixtureManager = "registry-hub-test-fixture"

func shouldQuiesce(result handoff.Result, scenario string, hasNext bool) bool {
	return hasNext && scenario != handoff.SmokeScenario && result.ExitCode == 0
}

func quiescePassedScenario(ctx context.Context, round, id, scenario string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	release, err := environment.ReleaseName(scenario, id)
	if err != nil {
		return err
	}
	prep, err := testkit.KubectlGet(ctx, handoff.Namespace, "configmap", prepName(id))
	if err != nil {
		return err
	}
	if testkit.ObjectString(prep, "metadata", "labels", handoff.RoundLabel) != round ||
		testkit.ObjectString(prep, "metadata", "labels", handoff.RunLabel) != id ||
		testkit.ObjectString(prep, "metadata", "labels", handoff.RoleLabel) != prepRole ||
		testkit.ObjectString(prep, "metadata", "annotations", handoff.ReleaseAnnotation) != release {
		return fmt.Errorf("prepared release ownership changed for run %s", id)
	}
	selector := releaseLabel + "=" + release
	workloads, err := testkit.KubectlList(ctx, handoff.Namespace, "get", "deployments,statefulsets", "-l", selector)
	if err != nil {
		return err
	}
	for _, workload := range workloads {
		target, version, err := scaleTarget(workload, release)
		if err != nil {
			return err
		}
		if _, err := kubectl(ctx, "scale", target, "--replicas=0", "--resource-version="+version); err != nil {
			return err
		}
	}
	helpers, err := testkit.KubectlList(ctx, handoff.Namespace, "get", "pods", "-l", testIDLabel+"="+id+","+fixtureManagerLabel+"="+fixtureManager)
	if err != nil {
		return err
	}
	for _, helper := range helpers {
		if shouldDeleteHelper(helper, id) {
			if err := deleteObject(ctx, helper.Raw); err != nil {
				return err
			}
		}
	}
	pods, err := testkit.KubectlList(ctx, handoff.Namespace, "get", "pods", "-l", selector)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if releaseWorkloadPod(pod, release) {
			if _, err := kubectl(ctx, "wait", "--for=delete", "pod/"+pod.Name, "--timeout=90s"); err != nil && !testkit.IsNotFound(err) {
				return err
			}
		}
	}
	fmt.Printf("Quiesced passed scenario %s (run %s, release %s)\n", scenario, id, release)
	return nil
}

func scaleTarget(workload testkit.Object, release string) (target, version string, err error) {
	kind := map[string]string{"Deployment": "deployment", "StatefulSet": "statefulset"}[workload.Kind]
	version = testkit.String(workload.Metadata["resourceVersion"])
	if kind == "" || workload.Name == "" || workload.UID == "" || version == "" ||
		workload.Labels[releaseLabel] != release || workload.Metadata["namespace"] != handoff.Namespace {
		return "", "", fmt.Errorf("invalid workload ownership in passed release %s", release)
	}
	return kind + "/" + workload.Name, version, nil
}

func shouldDeleteHelper(pod testkit.Object, id string) bool {
	phase := testkit.ObjectString(pod.Raw, "status", "phase")
	return pod.Kind == "Pod" && pod.Name != podName(id) && pod.Labels[testIDLabel] == id &&
		pod.Labels[fixtureManagerLabel] == fixtureManager && (phase == "Running" || phase == "Pending")
}

func releaseWorkloadPod(pod testkit.Object, release string) bool {
	if pod.Labels[releaseLabel] != release {
		return false
	}
	for _, raw := range testkit.Slice(pod.Metadata["ownerReferences"]) {
		owner := testkit.Map(raw)
		if owner["controller"] == true && (owner["kind"] == "ReplicaSet" || owner["kind"] == "StatefulSet") {
			return true
		}
	}
	return false
}
