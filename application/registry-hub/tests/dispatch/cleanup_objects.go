package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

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
