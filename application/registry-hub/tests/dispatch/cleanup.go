package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/environment"
	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

const cleanupTimeout = 12 * time.Minute

func stepZero(ctx context.Context, current string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	markers, err := listObjects(ctx, "configmaps", handoff.RoleLabel+"="+roundRole)
	if err != nil {
		return fmt.Errorf("step-0 list round markers: %w", err)
	}
	for _, marker := range markers {
		id := testkit.ObjectString(marker, "metadata", "labels", handoff.RoundLabel)
		if id == current || testkit.ObjectString(marker, "data", "state") != "finished" {
			continue
		}
		if err := cleanRound(ctx, id, marker); err != nil {
			return fmt.Errorf("step-0 round %s: %w", id, err)
		}
	}
	return nil
}

func cleanupRun(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	if err := cleanupRunObjects(ctx, id); err != nil {
		return fmt.Errorf("cleanup %s: %w", id, err)
	}
	return nil
}

func cleanupRunObjects(ctx context.Context, id string) error {
	marker, err := testkit.KubectlGet(ctx, handoff.Namespace, "configmap", roundName(id))
	if err == nil {
		return cleanRound(ctx, id, marker)
	}
	if !testkit.IsNotFound(err) {
		return err
	}
	objects, err := listScenarioObjects(ctx, id)
	if err != nil {
		return err
	}
	for _, object := range objects {
		round := testkit.ObjectString(object, "metadata", "labels", handoff.RoundLabel)
		if round == "" {
			continue
		}
		if err := testkit.ValidateRunID(round); err != nil {
			return err
		}
		marker, err := testkit.KubectlGet(ctx, handoff.Namespace, "configmap", roundName(round))
		if err != nil {
			return err
		}
		if err := verifyRound(marker, round); err != nil {
			return err
		}
		if testkit.ObjectString(marker, "data", "state") == "prepared" {
			return cleanRound(ctx, round, marker)
		}
		return cleanScenario(ctx, id, round)
	}
	if len(objects) != 0 {
		return fmt.Errorf("round ownership for run %s could not be verified", id)
	}
	return nil
}

func verifyRound(marker fields, id string) error {
	if err := testkit.ValidateRunID(id); err != nil {
		return err
	}
	state := testkit.ObjectString(marker, "data", "state")
	if testkit.ObjectString(marker, "metadata", "labels", handoff.RoleLabel) != roundRole ||
		testkit.ObjectString(marker, "metadata", "labels", handoff.RoundLabel) != id ||
		testkit.ObjectString(marker, "metadata", "name") != roundName(id) || (state != "finished" && state != "prepared") {
		return fmt.Errorf("round %s is active or its ownership could not be verified", id)
	}
	return nil
}

func cleanRound(ctx context.Context, id string, marker fields) error {
	if err := verifyRound(marker, id); err != nil {
		return err
	}
	// A replace guarded by resourceVersion prevents env-prep handoff from racing with deletion.
	if testkit.ObjectString(marker, "data", "state") == "prepared" {
		if err := transitionRound(ctx, id, "prepared", "finished"); err != nil {
			return err
		}
	}
	objects, err := listObjects(ctx, "pods,configmaps", handoff.RoundLabel+"="+id)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for key := range testkit.Map(marker["data"]) {
		if run, ok := strings.CutPrefix(key, roundRunPrefix); ok {
			seen[run] = true
		}
	}
	for _, object := range objects {
		run := testkit.ObjectString(object, "metadata", "labels", handoff.RunLabel)
		if run != "" {
			seen[run] = true
		}
	}
	runs := make([]string, 0, len(seen))
	for run := range seen {
		runs = append(runs, run)
	}
	slices.Sort(runs)
	for _, run := range runs {
		if err := cleanScenario(ctx, run, id); err != nil {
			return err
		}
	}
	return deleteObject(ctx, marker)
}

func cleanScenario(ctx context.Context, id, round string) error {
	if err := testkit.ValidateRunID(id); err != nil {
		return err
	}
	// Only a matching dispatch-created marker authorizes uninstalling a release.
	prep, err := testkit.KubectlGet(ctx, handoff.Namespace, "configmap", prepName(id))
	if err != nil && !testkit.IsNotFound(err) {
		return err
	}
	if err == nil {
		release, err := environment.ReleaseName(testkit.ObjectString(prep, "data", "scenario"), id)
		if err != nil || testkit.ObjectString(prep, "metadata", "labels", handoff.RoleLabel) != prepRole ||
			testkit.ObjectString(prep, "metadata", "labels", handoff.RoundLabel) != round ||
			testkit.ObjectString(prep, "metadata", "annotations", handoff.ReleaseAnnotation) != release {
			return fmt.Errorf("unexpected ownership of %s", prepName(id))
		}
	}
	objects, err := listScenarioObjects(ctx, id)
	if err != nil {
		return err
	}
	slices.SortFunc(objects, func(a, b fields) int { return deletionOrder(a) - deletionOrder(b) })
	for _, object := range objects {
		if deletionOrder(object) == 2 {
			continue
		}
		if err := deleteObject(ctx, object); err != nil {
			return err
		}
	}
	if prep != nil {
		release := testkit.ObjectString(prep, "metadata", "annotations", handoff.ReleaseAnnotation)
		if err := (environment.Environment{}).DestroyPrepared(ctx, id, release); err != nil {
			return err
		}
		if err := deleteObject(ctx, prep); err != nil {
			return err
		}
	}
	remaining, err := listScenarioObjects(ctx, id)
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return fmt.Errorf("run %s still has %d labeled objects", id, len(remaining))
	}
	return nil
}

func listScenarioObjects(ctx context.Context, id string) ([]fields, error) {
	const kinds = "pods,secrets,configmaps,services,networkpolicies"
	objectsByIdentity := make(map[string]fields)
	for _, label := range []string{handoff.RunLabel, "registry-hub.io/test-id"} {
		objects, err := listObjects(ctx, kinds, label+"="+id)
		if err != nil {
			return nil, err
		}
		for _, object := range objects {
			kind, name, _, _, err := deletionTarget(object)
			if err != nil {
				return nil, err
			}
			identity := kind + "/" + name
			if previous, exists := objectsByIdentity[identity]; exists && testkit.ObjectString(previous, "metadata", "uid") != testkit.ObjectString(object, "metadata", "uid") {
				return nil, fmt.Errorf("object %s changed during cleanup discovery", identity)
			}
			objectsByIdentity[identity] = object
		}
	}
	result := make([]fields, 0, len(objectsByIdentity))
	for _, object := range objectsByIdentity {
		result = append(result, object)
	}
	return result, nil
}

func deletionOrder(object fields) int {
	switch testkit.ObjectString(object, "metadata", "labels", handoff.RoleLabel) {
	case handoff.Container:
		return 0
	case prepRole:
		return 2
	default:
		return 1
	}
}

func listObjects(ctx context.Context, kind, selector string) ([]fields, error) {
	list, err := testkit.KubectlJSON(ctx, handoff.Namespace, "get", kind, "-l", selector)
	if err != nil {
		return nil, err
	}
	var objects []fields
	for _, raw := range testkit.Slice(list["items"]) {
		objects = append(objects, testkit.Map(raw))
	}
	return objects, nil
}

func deletionTarget(object fields) (kind, name, uid, path string, err error) {
	resource := ""
	switch object["kind"] {
	case "Pod":
		kind, resource = "pod", "pods"
	case "ConfigMap":
		kind, resource = "configmap", "configmaps"
	case "Secret":
		kind, resource = "secret", "secrets"
	case "Service":
		kind, resource = "service", "services"
	case "NetworkPolicy":
		kind, resource = "networkpolicy", "networkpolicies"
	default:
		return "", "", "", "", fmt.Errorf("unexpected cleanup kind %q", object["kind"])
	}
	name, uid = testkit.ObjectString(object, "metadata", "name"), testkit.ObjectString(object, "metadata", "uid")
	if name == "" || uid == "" || testkit.ObjectString(object, "metadata", "namespace") != handoff.Namespace {
		return "", "", "", "", fmt.Errorf("object identity missing during cleanup")
	}
	path = "/api/v1/namespaces/" + handoff.Namespace + "/" + resource + "/" + name
	if kind == "networkpolicy" {
		path = "/apis/networking.k8s.io/v1/namespaces/" + handoff.Namespace + "/" + resource + "/" + name
	}
	return kind, name, uid, path, nil
}

func deleteObject(ctx context.Context, object fields) error {
	kind, name, uid, path, err := deletionTarget(object)
	if err != nil {
		return err
	}
	options := fields{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": fields{"uid": uid}}
	if kind == "pod" {
		options["gracePeriodSeconds"] = 5
	}
	body, err := json.Marshal(options)
	if err != nil {
		return err
	}
	result, err := testkit.CommandInput(ctx, body, "kubectl", "delete", "--raw", path, "-f", "-")
	if err != nil && testkit.IsNotFound(fmt.Errorf("%s", result.Stderr)) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete %s/%s: %w: %s", kind, name, err, result.Stderr)
	}
	if _, err := kubectl(ctx, "wait", "--for=delete", kind+"/"+name, "--timeout=60s"); err != nil && !testkit.IsNotFound(err) {
		return err
	}
	fmt.Printf("Deleted %s/%s\n", kind, name)
	return nil
}
