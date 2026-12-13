package idlewritebudget

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func addCrashObserver(ctx context.Context, env testkit.CaseContext, uid string) error {
	observer := map[string]any{
		"name": observerName, "image": "container-registry-mirror.internal.home.geekcity.tech:32443/docker.io/library/busybox:1.37.0",
		"command":         []string{"/bin/busybox", "sleep", "86400"},
		"securityContext": map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []string{"ALL"}}},
		"resources":       map[string]any{"requests": map[string]string{"cpu": "5m", "memory": "4Mi"}, "limits": map[string]string{"cpu": "100m", "memory": "16Mi"}},
	}
	return deploymentPatch(ctx, env, uid,
		patchOp{"test", "/spec/replicas", 1}, patchOp{"add", podTemplate + "/shareProcessNamespace", true}, patchOp{"add", podTemplate + "/containers/-", observer})
}

type patchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

func deploymentPatch(ctx context.Context, env testkit.CaseContext, uid string, ops ...patchOp) error {
	patch, err := json.Marshal(append([]patchOp{{"test", "/metadata/uid", uid}}, ops...))
	if err != nil {
		return err
	}
	_, err = testkit.Command(ctx, "kubectl", "-n", env.Namespace, "patch", "deployment/"+env.Fullname, "--type=json", "-p", string(patch))
	return err
}

func restoreDeployment(ctx context.Context, env testkit.CaseContext, uid string, originalShare any) error {
	current, err := testkit.KubectlGetObject(ctx, env.Namespace, "deployment", env.Fullname)
	if err != nil {
		return err
	}
	if current.UID != uid {
		return errors.New("refusing to restore a replaced deployment")
	}
	spec := testkit.Map(current.Raw["spec"])
	template := testkit.Map(testkit.Map(spec["template"])["spec"])
	containers := testkit.Slice(template["containers"])
	ops := []patchOp{}
	if testkit.Int(spec["replicas"]) != 1 {
		ops = append(ops, patchOp{"replace", "/spec/replicas", 1})
	}
	if len(containers) == 2 && testkit.Map(containers[1])["name"] == observerName {
		share := patchOp{"remove", podTemplate + "/shareProcessNamespace", nil}
		if originalShare != nil {
			share = patchOp{"replace", podTemplate + "/shareProcessNamespace", originalShare}
		}
		ops = append(ops, patchOp{"test", podTemplate + "/containers/1/name", observerName}, patchOp{"remove", podTemplate + "/containers/1", nil}, share)
	} else if len(containers) != 1 || template["shareProcessNamespace"] != originalShare {
		return errors.New("refusing to restore an unexpected pod template")
	}
	if len(ops) > 0 {
		if err := deploymentPatch(ctx, env, uid, ops...); err != nil {
			return err
		}
	}
	if err := rollout(ctx, env); err != nil {
		return err
	}
	current, err = testkit.KubectlGetObject(ctx, env.Namespace, "deployment", env.Fullname)
	if err != nil {
		return err
	}
	spec = testkit.Map(current.Raw["spec"])
	status := testkit.Map(current.Raw["status"])
	if current.UID != uid || testkit.Int(spec["replicas"]) != 1 || testkit.Int(status["replicas"]) != 1 || testkit.Int(status["readyReplicas"]) != 1 {
		return errors.New("backend was not restored to 1/1 Ready")
	}
	return nil
}

func rollout(ctx context.Context, env testkit.CaseContext) error {
	_, err := testkit.Command(ctx, "kubectl", "-n", env.Namespace, "rollout", "status", "deployment/"+env.Fullname, "--timeout=150s")
	return err
}

func scale(ctx context.Context, env testkit.CaseContext, count, expected int) error {
	_, err := testkit.Command(ctx, "kubectl", "-n", env.Namespace, "scale", "deployment/"+env.Fullname, "--replicas="+strconv.Itoa(count), "--current-replicas="+strconv.Itoa(expected))
	return err
}

func readyReplicas(ctx context.Context, env testkit.CaseContext, deployment testkit.Object, auth testkit.BasicCredential, count int) ([]replica, error) {
	list, err := testkit.KubectlList(ctx, env.Namespace, "get", "replicasets", "-l", "app.kubernetes.io/instance="+env.Release)
	if err != nil {
		return nil, err
	}
	pods, err := testkit.KubectlList(ctx, env.Namespace, "get", "pods", "-l", "app.kubernetes.io/instance="+env.Release)
	if err != nil {
		return nil, err
	}
	client := testkit.NewHTTPClient(5*time.Second, nil)
	result := []replica{}
	for _, pod := range pods {
		owned := false
		for _, rs := range list {
			if controllerUID(rs, deployment.UID) && controllerUID(pod, rs.UID) {
				owned = true
				break
			}
		}
		if !owned || pod.Metadata["deletionTimestamp"] != nil {
			continue
		}
		status := testkit.Map(pod.Raw["status"])
		ip := testkit.String(status["podIP"])
		if net.ParseIP(ip) == nil {
			return nil, fmt.Errorf("backend %s lacks a pod IP", pod.Name)
		}
		endpoint := "http://" + net.JoinHostPort(ip, "8081")
		data, err := adminRead(ctx, client, &auth, endpoint+"/api/v1/status")
		if err != nil {
			return nil, fmt.Errorf("read status from %s: %w", pod.Name, err)
		}
		var identity struct {
			InstanceID string
			Ready      bool
		}
		if err := json.Unmarshal(data, &identity); err != nil {
			return nil, err
		}
		if !identity.Ready || identity.InstanceID == "" {
			return nil, fmt.Errorf("backend %s is not ready or has no identity", pod.Name)
		}
		result = append(result, replica{pod.Name, pod.UID, endpoint, identity.InstanceID})
	}
	if len(result) != count || result[0].instance == result[1].instance {
		return nil, fmt.Errorf("expected %d distinct Ready replicas, found %d", count, len(result))
	}
	return result, nil
}
