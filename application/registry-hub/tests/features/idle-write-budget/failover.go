package idlewritebudget

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases/support"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

const (
	queueName     = "inventory"
	queueLeaseKey = "leases/background/queue/" + queueName
	observerName  = "qa-crash-observer"
	podTemplate   = "/spec/template/spec"
)

type leaseState struct {
	Owner, State          string
	FencingToken          uint64
	AcquiredAt, ExpiresAt time.Time
}

func (l leaseState) instance() string { instance, _, _ := strings.Cut(l.Owner, "/"); return instance }

type replica struct{ name, uid, adminURL, instance string }

type failoverResult struct {
	Queue                                                   string
	OldPod, Survivor                                        string
	OldLease, NewLease                                      leaseState
	SignalRequestedAt, OldProcessGoneAt, NewLeaseObservedAt time.Time
	OldPodDeletionTimestamp, RestoreError                   string `json:",omitempty"`
	RestoredReady                                           bool
	Seconds                                                 float64
	Gauges                                                  map[string]int
}

func runFailover(ctx context.Context, env testkit.CaseContext) (runErr error) {
	pg, err := openPostgres(ctx, env)
	if err != nil {
		return err
	}
	auth, err := support.ReadAdminCredential(ctx, env)
	if err != nil {
		return err
	}
	deployment, err := testkit.KubectlGetObject(ctx, env.Namespace, "deployment", env.Fullname)
	if err != nil {
		return err
	}
	spec := testkit.Map(deployment.Raw["spec"])
	template := testkit.Map(testkit.Map(spec["template"])["spec"])
	containers := testkit.Slice(template["containers"])
	if deployment.UID == "" || deployment.Labels["app.kubernetes.io/instance"] != env.Release || testkit.Int(spec["replicas"]) != 1 || len(containers) != 1 || testkit.Map(containers[0])["name"] != "backend" || template["shareProcessNamespace"] == true {
		return errors.New("unexpected backend deployment ownership, replica count, or pod template")
	}
	result := failoverResult{Queue: queueName}
	defer func() { runErr = errors.Join(runErr, evidence(env, "failover", result)) }()
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
		defer cancel()
		err := restoreDeployment(cleanup, env, deployment.UID, template["shareProcessNamespace"])
		result.RestoredReady = err == nil
		if err != nil {
			result.RestoreError = err.Error()
		}
		runErr = errors.Join(runErr, err)
	}()
	if err := addCrashObserver(ctx, env, deployment.UID); err != nil {
		return err
	}
	if err := rollout(ctx, env); err != nil {
		return err
	}
	if err := scale(ctx, env, 2, 1); err != nil {
		return err
	}
	if err := rollout(ctx, env); err != nil {
		return err
	}
	replicas, err := readyReplicas(ctx, env, deployment, auth, 2)
	if err != nil {
		return err
	}
	result.Gauges, err = awaitGauges(ctx, pg, auth, replicas)
	if err != nil {
		return err
	}
	old, survivor, lease, err := resolveHolder(ctx, pg, replicas)
	if err != nil {
		return err
	}
	result.OldPod, result.Survivor, result.OldLease = old.name, survivor.name, lease
	if err := crashAndObserve(ctx, env, pg, old, survivor, &result); err != nil {
		return err
	}
	return pass(env, map[string]any{"queue": result.Queue, "takeoverSeconds": result.Seconds, "oldToken": lease.FencingToken, "newToken": result.NewLease.FencingToken, "metricSeries": result.Gauges})
}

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

func resolveHolder(ctx context.Context, pg postgres, replicas []replica) (replica, replica, leaseState, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var current leaseState
	var old, survivor replica
	err := retry(ctx, time.Second, func() error {
		current = leaseState{}
		if err := pg.object(ctx, queueLeaseKey, &current); err != nil {
			return err
		}
		if current.State != "held" || current.FencingToken == 0 || time.Until(current.ExpiresAt) < 8*time.Second {
			return fmt.Errorf("queue lease is not held by a live test replica")
		}
		for i, item := range replicas {
			if item.instance == current.instance() {
				old, survivor = item, replicas[1-i]
				return nil
			}
		}
		return fmt.Errorf("queue holder is not one of the two observed backend instances")
	})
	return old, survivor, current, err
}

func crashAndObserve(ctx context.Context, env testkit.CaseContext, pg postgres, old, survivor replica, result *failoverResult) error {
	// On scale-down Kubernetes prefers deleting the pod with a lower deletion cost.
	if _, err := testkit.Command(ctx, "kubectl", "-n", env.Namespace, "annotate", "pod/"+survivor.name, "controller.kubernetes.io/pod-deletion-cost=10000"); err != nil {
		return err
	}
	target, err := testkit.KubectlGetObject(ctx, env.Namespace, "pod", old.name)
	if err != nil {
		return err
	}
	if target.UID != old.uid || target.Metadata["deletionTimestamp"] != nil {
		return errors.New("refusing to signal a replaced or terminating pod")
	}
	var held leaseState
	if err := pg.object(ctx, queueLeaseKey, &held); err != nil {
		return err
	}
	if held.State != "held" || held.Owner != result.OldLease.Owner || held.FencingToken != result.OldLease.FencingToken || time.Until(held.ExpiresAt) < 8*time.Second {
		return errors.New("queue holder changed or its lease neared expiry before SIGKILL")
	}
	result.OldLease = held
	start := time.Now()
	result.SignalRequestedAt = start.UTC()
	deadline, cancel := context.WithDeadline(ctx, start.Add(40*time.Second))
	defer cancel()
	if _, err := testkit.Command(deadline, "kubectl", "-n", env.Namespace, "exec", "pod/"+old.name, "-c", observerName, "--", "/bin/sh", "-ec", `
 set -- $(pidof registry-hub)
 test "$#" -eq 1 && test "$1" -gt 1
 kill -KILL "$1"
 for step in 1 2 3 4 5 6 7 8 9 10; do
   if ! kill -0 "$1" 2>/dev/null; then exit 0; fi
   sleep 0.1
 done
 exit 1`); err != nil {
		return fmt.Errorf("SIGKILL of old backend was not confirmed: %w", err)
	}
	result.OldProcessGoneAt = time.Now().UTC()
	if err := scale(deadline, env, 1, 2); err != nil {
		return err
	}
	return retry(deadline, 500*time.Millisecond, func() error {
		if result.OldPodDeletionTimestamp == "" {
			pod, err := testkit.KubectlGetObject(deadline, env.Namespace, "pod", old.name)
			switch {
			case testkit.IsNotFound(err):
				result.OldPodDeletionTimestamp = "deleted"
			case err != nil:
				return err
			default:
				result.OldPodDeletionTimestamp = testkit.String(pod.Metadata["deletionTimestamp"])
			}
			if result.OldPodDeletionTimestamp == "" {
				return errors.New("old backend pod is still present after scale-down")
			}
		}
		var current leaseState
		if err := pg.object(deadline, queueLeaseKey, &current); err != nil {
			return err
		}
		result.NewLease = current
		if current.State != "held" || current.instance() != survivor.instance || current.FencingToken <= result.OldLease.FencingToken {
			return fmt.Errorf("survivor has not acquired the queue with a higher fencing token")
		}
		result.NewLeaseObservedAt = time.Now().UTC()
		result.Seconds = time.Since(start).Seconds()
		if result.Seconds > 40 {
			return fmt.Errorf("takeover exceeded 40 seconds: %.3f", result.Seconds)
		}
		return nil
	})
}
