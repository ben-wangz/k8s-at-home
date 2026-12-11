package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

type fields = map[string]any

func kubectl(ctx context.Context, args ...string) (testkit.CommandResult, error) {
	return testkit.Command(ctx, "kubectl", append([]string{"-n", handoff.Namespace}, args...)...)
}

func create(ctx context.Context, object fields) (fields, error) {
	return writeObject(ctx, "create", object)
}

func writeObject(ctx context.Context, operation string, object fields) (fields, error) {
	data, err := json.Marshal(object)
	if err != nil {
		return nil, err
	}
	result, err := testkit.CommandInput(ctx, data, "kubectl", "-n", handoff.Namespace, operation, "-f", "-", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", operation, object["kind"], err, strings.TrimSpace(string(result.Stderr)))
	}
	var created fields
	err = json.Unmarshal(result.Stdout, &created)
	return created, err
}

func namespaceObject(kind, name string, labels map[string]string) fields {
	return fields{"apiVersion": "v1", "kind": kind, "metadata": fields{"namespace": handoff.Namespace, "name": name, "labels": labels}}
}

const fixtureMount = "/run/fixture"

func podObject(opt options, id, scenario, release, revision, upstreamImage string, budget int) fields {
	digest := handoff.ImageDigest(opt.image)
	pod := namespaceObject("Pod", podName(id), map[string]string{handoff.RunLabel: id, handoff.RoleLabel: handoff.Container, handoff.RoundLabel: opt.id})
	meta := testkit.Map(pod["metadata"])
	meta["annotations"] = map[string]string{handoff.RevisionAnnotation: revision}
	env := []fields{{"name": "CASE_RUNNER_POD_IP", "valueFrom": fields{"fieldRef": fields{"fieldPath": "status.podIP"}}}}
	for _, item := range [][2]string{{"CASE_RUNNER_RUN_ID", id}, {"CASE_RUNNER_SCENARIO", scenario}, {"CASE_RUNNER_EXPECTED_COMMIT", revision},
		{"CASE_RUNNER_IMAGE_DIGEST", digest}, {"CASE_RUNNER_SUT_IMAGE", opt.sutImage}, {"CASE_RUNNER_STATE_FIXTURE", opt.stateImage},
		{"CASE_RUNNER_UPSTREAM_FIXTURE", upstreamImage}, {"CASE_RUNNER_SMOKE_FAIL", fmt.Sprint(opt.injectFailure)}} {
		env = append(env, fields{"name": item[0], "value": item[1]})
	}
	for _, name := range []string{
		"REGISTRY_HUB_TEST_ZOT_IMAGE", "REGISTRY_HUB_TEST_PROBE_IMAGE", "REGISTRY_HUB_TEST_PLATFORM",
		"REGISTRY_HUB_TEST_REGISTRY_IMAGE_REPOSITORY", "REGISTRY_HUB_TEST_REGISTRY_IMAGE_DIGEST",
	} {
		if value := os.Getenv(name); value != "" {
			env = append(env, fields{"name": name, "value": value})
		}
	}
	container := fields{"name": handoff.Container, "image": opt.image, "env": env, "args": []string(opt.selected),
		"terminationMessagePolicy": "FallbackToLogsOnError", "resources": fields{
			"requests": fields{"cpu": "100m", "memory": "128Mi"}, "limits": fields{"cpu": "1", "memory": "1Gi"}},
		"securityContext": fields{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": fields{"drop": []string{"ALL"}}},
		"volumeMounts":    []fields{{"name": "work", "mountPath": "/tmp"}},
	}
	spec := fields{"serviceAccountName": "rh-case-runner", "restartPolicy": "Never", "enableServiceLinks": false,
		"activeDeadlineSeconds": budget + 600, "terminationGracePeriodSeconds": 5, "containers": []fields{container},
		"securityContext": fields{"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532, "seccompProfile": fields{"type": "RuntimeDefault"}},
		"volumes":         []fields{{"name": "work", "emptyDir": fields{}}},
	}
	if scenario != handoff.SmokeScenario {
		spec["volumes"] = append(spec["volumes"].([]fields), fields{"name": "values", "configMap": fields{"name": prepName(id), "items": []fields{
			{"key": "scenario-values.yaml", "path": "scenario-values.yaml"}, {"key": "environment-values.yaml", "path": "environment-values.yaml"},
		}}})
		container["volumeMounts"] = append(container["volumeMounts"].([]fields), fields{"name": "values", "mountPath": fixtureMount, "readOnly": true})
		if release != "" {
			spec["affinity"] = fields{"podAntiAffinity": fields{
				"preferredDuringSchedulingIgnoredDuringExecution": []fields{{
					"weight": 100,
					"podAffinityTerm": fields{
						"topologyKey": "kubernetes.io/hostname",
						"labelSelector": fields{"matchLabels": map[string]string{
							"app.kubernetes.io/instance":  release,
							"app.kubernetes.io/component": "registry",
						}},
					},
				}},
			}}
		}
	}
	pod["spec"] = spec
	return pod
}

func podName(id string) string  { return "rh-case-runner-" + id }
func prepName(id string) string { return "rh-case-prep-" + id }

func awaitPod(ctx context.Context, opt options, id, scenario, revision, uid string, budget int) (handoff.Result, error) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, opt.pullTimeout+time.Duration(budget+620)*time.Second)
	defer cancel()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		pod, err := testkit.KubectlGet(ctx, handoff.Namespace, "pod", podName(id))
		if err != nil {
			return handoff.Result{}, err
		}
		if testkit.ObjectString(pod, "metadata", "uid") != uid {
			return handoff.Result{}, fmt.Errorf("runner Pod identity changed")
		}
		result, done, err := readPod(pod, opt, id, scenario, revision, time.Since(started))
		if done || err != nil {
			return result, err
		}
		select {
		case <-ctx.Done():
			return handoff.Result{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func readPod(pod fields, opt options, id, scenario, revision string, elapsed time.Duration) (handoff.Result, bool, error) {
	status := testkit.Map(pod["status"])
	phase := testkit.String(status["phase"])
	running := false
	for _, raw := range testkit.Slice(status["containerStatuses"]) {
		container := testkit.Map(raw)
		if container["name"] != handoff.Container {
			continue
		}
		state := testkit.Map(container["state"])
		running = state["running"] != nil
		if phase == "Succeeded" || phase == "Failed" {
			if terminated := testkit.Map(state["terminated"]); terminated != nil && testkit.Int(terminated["signal"]) == 0 {
				result, err := handoff.Decode(testkit.String(terminated["message"]), id, scenario, revision, handoff.ImageDigest(opt.image), int(testkit.Int(terminated["exitCode"])))
				if err != nil {
					return result, true, fmt.Errorf("%s (Pod %s, container %s)", err, phase, testkit.String(terminated["reason"]))
				}
				return result, true, nil
			}
		}
		waiting := testkit.Map(state["waiting"])
		message := strings.ToLower(testkit.String(waiting["message"]))
		if waiting["reason"] == "InvalidImageName" || (waiting["reason"] == "ErrImagePull" && (strings.Contains(message, "not found") || strings.Contains(message, "manifest unknown"))) {
			return handoff.Result{}, true, fmt.Errorf("image cannot be pulled: %s", testkit.String(waiting["message"]))
		}
	}
	if phase == "Failed" || phase == "Succeeded" {
		return handoff.Result{}, true, fmt.Errorf("Pod %s: %s", phase, testkit.String(status["reason"]))
	}
	if !running && elapsed >= opt.pullTimeout {
		return handoff.Result{}, true, fmt.Errorf("runner Pod did not start within %s", opt.pullTimeout)
	}
	return handoff.Result{}, false, nil
}
