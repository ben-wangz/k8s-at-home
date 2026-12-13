package referrersmigration

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func (fixture zotFixture) Restore(ctx context.Context) error {
	if err := patchServiceSelector(ctx, fixture.namespace, fixture.serviceName, fixture.originalSelector); err != nil {
		return err
	}
	if err := waitEndpoint(ctx, fixture, fixture.podIP, true); err != nil {
		return fmt.Errorf("Registry Service did not return to the chart Deployment: %w", err)
	}
	if _, err := testkit.Command(ctx, "kubectl", "-n", fixture.namespace, "delete", "pod", fixture.podName, "--wait=true", "--timeout=60s"); err != nil && !testkit.IsNotFound(err) {
		return err
	}
	if _, err := testkit.Command(ctx, "kubectl", "-n", fixture.namespace, "delete", "configmap", fixture.configMapName, "--wait=true", "--timeout=30s"); err != nil && !testkit.IsNotFound(err) {
		return err
	}
	if err := waitEndpoint(ctx, fixture, fixture.podIP, true); err != nil {
		return fmt.Errorf("Registry Service did not return to the chart Deployment: %w", err)
	}
	return nil
}

func registryPodName(ctx context.Context, namespace string, selector map[string]any) (string, error) {
	keys := make([]string, 0, len(selector))
	for key := range selector {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+testkit.String(selector[key]))
	}
	output, err := testkit.Command(ctx, "kubectl", "-n", namespace, "get", "pods", "-l", strings.Join(parts, ","), "-o", "json")
	if err != nil {
		return "", err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(output.Stdout, &list); err != nil {
		return "", fmt.Errorf("decode Registry Pod list: %w", err)
	}
	if len(list.Items) != 1 || list.Items[0].Metadata.Name == "" {
		return "", fmt.Errorf("Registry Deployment selector matched %d Pods, expected 1", len(list.Items))
	}
	return list.Items[0].Metadata.Name, nil
}

func scaleRegistry(ctx context.Context, fixture zotFixture, replicas int64) error {
	_, err := testkit.Command(ctx, "kubectl", "-n", fixture.namespace, "scale", "deployment/"+fixture.deploymentName, "--replicas="+fmt.Sprint(replicas))
	return err
}
