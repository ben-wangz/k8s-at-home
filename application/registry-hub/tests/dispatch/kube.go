package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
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
	return awaitRunnerPod(ctx, opt, id, scenario, revision, uid, budget, func(ctx context.Context) (fields, error) {
		return testkit.KubectlGet(ctx, handoff.Namespace, "pod", podName(id))
	})
}

func awaitRunnerPod(ctx context.Context, opt options, id, scenario, revision, uid string, budget int, getPod func(context.Context) (fields, error)) (handoff.Result, error) {
	startupNotice := time.Now().Add(opt.pullTimeout)
	ctx, cancel := context.WithTimeout(ctx, opt.pullTimeout+time.Duration(budget+620)*time.Second)
	defer cancel()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	lastObservation := "no status observed"
	observedStart, notified := false, false
	for {
		pod, err := getPod(ctx)
		if err != nil {
			return handoff.Result{}, fmt.Errorf("observe runner Pod (last observed: %s): %w", lastObservation, err)
		}
		if testkit.ObjectString(pod, "metadata", "uid") != uid {
			return handoff.Result{}, fmt.Errorf("runner Pod identity changed")
		}
		observation := observeRunnerPod(pod)
		lastObservation = observation.description
		result, done, err := readPodResult(observation, opt, id, scenario, revision)
		if done || err != nil {
			return result, err
		}
		if observation.running && !observedStart {
			observedStart = true
			if notified {
				fmt.Printf("Runner Pod %s: %s\n", podName(id), lastObservation)
			}
		}
		if !observedStart && !notified && !time.Now().Before(startupNotice) {
			notified = true
			fmt.Printf("Runner Pod %s after %s: %s; continuing within the overall timeout\n", podName(id), opt.pullTimeout, lastObservation)
		}
		select {
		case <-ctx.Done():
			return handoff.Result{}, fmt.Errorf("wait for runner Pod (last observed: %s): %w", lastObservation, ctx.Err())
		case <-ticker.C:
		}
	}
}

type runnerPodObservation struct {
	phase, description, reason string
	running                    bool
	waiting, terminated        fields
}

func observeRunnerPod(pod fields) runnerPodObservation {
	status := testkit.Map(pod["status"])
	observation := runnerPodObservation{phase: testkit.String(status["phase"]), reason: testkit.String(status["reason"])}
	for _, raw := range testkit.Slice(status["containerStatuses"]) {
		container := testkit.Map(raw)
		if container["name"] != handoff.Container {
			continue
		}
		state := testkit.Map(container["state"])
		observation.running = state["running"] != nil
		observation.waiting = testkit.Map(state["waiting"])
		observation.terminated = testkit.Map(state["terminated"])
		break
	}
	var detail string
	waitingReason := testkit.String(observation.waiting["reason"])
	switch {
	case len(observation.terminated) > 0:
		detail = "runner container terminated"
	case observation.running:
		detail = "runner container started and running"
	case testkit.ObjectString(pod, "spec", "nodeName") == "" && (observation.phase == "Pending" || observation.phase == ""):
		detail = "waiting for scheduling"
	case waitingReason == "ErrImagePull" || waitingReason == "ImagePullBackOff" || waitingReason == "Pulling" || waitingReason == "InvalidImageName":
		detail = "image pull pending (" + waitingReason + ")"
	case waitingReason != "":
		detail = "runner container waiting (" + waitingReason + ")"
	default:
		detail = "runner container status unavailable"
	}
	observation.description = fmt.Sprintf("Pod phase=%q, %s", observation.phase, detail)
	return observation
}

func readPodResult(observation runnerPodObservation, opt options, id, scenario, revision string) (handoff.Result, bool, error) {
	// With restartPolicy Never, the container exit is final even if Pod phase still says Running.
	if terminated := observation.terminated; len(terminated) > 0 {
		if signal := testkit.Int(terminated["signal"]); signal != 0 {
			return handoff.Result{}, true, fmt.Errorf("%s by signal %d: %s", observation.description, signal, testkit.String(terminated["reason"]))
		}
		result, err := handoff.Decode(testkit.String(terminated["message"]), id, scenario, revision, handoff.ImageDigest(opt.image), int(testkit.Int(terminated["exitCode"])))
		if err != nil {
			return result, true, fmt.Errorf("%s: %w (container reason %q)", observation.description, err, testkit.String(terminated["reason"]))
		}
		return result, true, nil
	}
	if observation.phase == "Failed" || observation.phase == "Succeeded" {
		return handoff.Result{}, true, fmt.Errorf("%s: %s", observation.description, observation.reason)
	}
	waiting := observation.waiting
	if message := testkit.String(waiting["message"]); isPermanentImagePullFailure(testkit.String(waiting["reason"]), message) {
		return handoff.Result{}, true, fmt.Errorf("%s: image cannot be pulled: %s", observation.description, message)
	}
	return handoff.Result{}, false, nil
}

var (
	// Require HTTP status context to distinguish response codes from numbers in headers or image references.
	imagePullHTTPStatus = regexp.MustCompile(`(?:^|[[:space:]("\[])(?:` +
		`(?:http(?: status(?: code)?)?|status(?: code)?|returned)(?: \[[^]\n]+\])?(?:[ \t]*:[ \t]*|[ \t]+)` +
		`|unexpected status from (?:token service|(?:get|head) request to https?://[^[:space:]]+):[ \t]+` +
		`)(401|403|404|408|429|5[0-9]{2})\b`)
	// Error words may appear in repository names, so a slash or dash is not a delimiter.
	retryableImagePullDetail = regexp.MustCompile(`(?:^|[[:space:]:("\[])(?:timeout|timed out|deadline exceeded|rate[ -]limit(?:ed|ing)?|too many requests|toomanyrequests|eof|connection (?:refused|reset)|no such host)(?:$|[[:space:]:,.;)"\]])`)
	permanentImagePullDetail = regexp.MustCompile(`(?:^|[[:space:]:("\[])(?:not found|manifest unknown|unauthorized|authentication required|denied|forbidden|insufficient_scope)(?:$|[[:space:]:,.;)"\]])`)
)

func isPermanentImagePullFailure(reason, message string) bool {
	switch reason {
	case "InvalidImageName":
		return true
	case "ErrImagePull", "ImagePullBackOff":
		// Backoff can carry the last pull failure. Bare backoff is retryable.
	default:
		return false
	}
	message = strings.ToLower(strings.TrimSpace(message))
	// A mirror or proxy can wrap several errors in one message. Retry if any cause looks transient.
	if retryableImagePullDetail.MatchString(message) {
		return false
	}
	permanent := permanentImagePullDetail.MatchString(message)
	for _, match := range imagePullHTTPStatus.FindAllStringSubmatch(message, -1) {
		switch match[1] {
		case "401", "403", "404":
			permanent = true
		default: // 408, 429, or 5xx
			return false
		}
	}
	return permanent
}
