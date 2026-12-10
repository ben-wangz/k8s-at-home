package initializerfaults

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/apimock"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
	"github.com/ben-wangz/registry-hub-tests/internal/testpod"
)

const accountDir = "/registry-hub-test-service-account"

func runScenario(ctx context.Context, env testkit.CaseContext, ip net.IP, preflight bool, name, barrier string, scenario func(*harness) (map[string]any, error)) (_ map[string]any, runErr error) {
	api, err := apimock.New(ip, barrier)
	if err != nil {
		return nil, err
	}
	defer api.Close()
	cluster := testpod.Cluster{Env: env}
	if preflight {
		id, err := testkit.GenerateRunID()
		if err != nil {
			return nil, err
		}
		probeCtx, cancel := context.WithTimeout(ctx, 75*time.Second)
		endpoint := "https://" + net.JoinHostPort(ip.String(), strconv.Itoa(api.Port)) + "/healthz"
		exit, err := cluster.Run(probeCtx, env.Release+"-external-init-"+id, testpod.BusyboxImage, map[string]any{
			"containers": []map[string]any{{"name": "callback", "image": testpod.BusyboxImage, "command": []string{"/bin/busybox", "wget", "-T", "8", "--no-check-certificate", "-O", "/dev/null", endpoint}}},
		})
		cancel()
		if err != nil || exit.Code != 0 {
			return nil, fmt.Errorf("environment: develop Pod could not reach mock API at %s (exit %d): %w", endpoint, exit.Code, errors.Join(err, errors.New(exit.Logs)))
		}
	}
	id, err := testkit.GenerateRunID()
	if err != nil {
		return nil, err
	}
	secret := env.Release + "-external-init-" + id
	if err := cluster.Create(ctx, "Secret", secret, map[string]any{"immutable": true, "data": api.ServiceAccountFiles()}); err != nil {
		return nil, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 18*time.Second)
		defer cancel()
		runErr = errors.Join(runErr, cluster.Delete(cleanup, "secret", secret))
	}()
	h := &harness{environment: env, identity: testIdentity(env), api: api, callbackIP: ip, secretName: secret, label: name}
	return scenario(h)
}

func (h *harness) runOne(ctx context.Context) error {
	exit, err := h.runPod(ctx)
	if err != nil {
		return err
	}
	if exit.Code != 0 {
		return fmt.Errorf("initializer exited %d: %s", exit.Code, exit.Logs)
	}
	return nil
}

func (h *harness) runPod(ctx context.Context) (testpod.Exit, error) {
	id, err := testkit.GenerateRunID()
	if err != nil {
		return testpod.Exit{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 95*time.Second)
	defer cancel()
	cluster := testpod.Cluster{Env: h.environment}
	fmt.Printf("initializer scenario %s: pod %s-external-init-%s\n", h.label, h.environment.Release, id)
	return cluster.Run(ctx, h.environment.Release+"-external-init-"+id, h.environment.ImageReference, map[string]any{
		"containers": []map[string]any{{"name": "initializer", "image": h.environment.ImageReference,
			"args": []string{"initialize"}, "env": h.variables(),
			"securityContext": map[string]any{"runAsUser": 0, "runAsGroup": 0, "allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []string{"ALL"}}},
			"volumeMounts":    []map[string]any{{"name": "mock-account", "mountPath": accountDir, "readOnly": true}},
		}},
		"volumes": []map[string]any{{"name": "mock-account", "secret": map[string]any{"secretName": h.secretName, "defaultMode": 0400}}},
	})
}

func (h *harness) variables() []map[string]string {
	id := h.identity
	values := [][2]string{
		{"KUBERNETES_SERVICE_HOST", h.callbackIP.String()}, {"KUBERNETES_SERVICE_PORT_HTTPS", strconv.Itoa(h.api.Port)},
		{"KUBERNETES_SERVICE_ACCOUNT_DIR", accountDir}, {"POD_NAMESPACE", h.environment.Namespace},
		{"REGISTRY_HUB_INIT_INSTANCE", id.Instance}, {"REGISTRY_HUB_INIT_SECRET_NAME", id.InternalSecret},
		{"REGISTRY_HUB_INIT_RECORD_NAME", id.InternalRecord}, {"REGISTRY_HUB_INIT_SCOPE", scopeHash("internal/" + id.Instance)},
		{"REGISTRY_HUB_INIT_SERVICE_NAME", id.Instance + "-registry"}, {"REGISTRY_HUB_INIT_AUTH", "true"},
		{"REGISTRY_HUB_INIT_TLS", "true"}, {"REGISTRY_HUB_INIT_HTTP_SECRET", "true"}, {"REGISTRY_HUB_INIT_AUTH_KEY", "config.json"},
		{"REGISTRY_HUB_INIT_HTPASSWD_KEY", "htpasswd"}, {"REGISTRY_HUB_INIT_CA_KEY", "ca.crt"},
		{"REGISTRY_HUB_INIT_CERTIFICATE_KEY", "tls.crt"}, {"REGISTRY_HUB_INIT_PRIVATE_KEY_KEY", "tls.key"},
		{"REGISTRY_HUB_INIT_HTTP_SECRET_KEY", "http-secret"}, {"REGISTRY_HUB_INIT_ADMIN_AUTH", "true"},
		{"REGISTRY_HUB_INIT_ADMIN_SECRET_NAME", id.AdminSecret}, {"REGISTRY_HUB_INIT_ADMIN_RECORD_NAME", id.AdminRecord},
		{"REGISTRY_HUB_INIT_ADMIN_SCOPE", scopeHash("admin/" + id.Instance)}, {"REGISTRY_HUB_INIT_ADMIN_KEY", "config.json"},
	}
	result := make([]map[string]string, 0, len(values))
	for _, value := range values {
		result = append(result, map[string]string{"name": value[0], "value": value[1]})
	}
	return result
}
