package defaultrender

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases/support"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

//go:embed case.json
var metadata embed.FS

func New() (testkit.Case, error) {
	definition, raw, err := testkit.LoadDefinition(metadata, "default-render")
	if err != nil {
		return testkit.Case{}, err
	}
	return testkit.Case{Definition: definition, Raw: raw, Run: Run}, nil
}

func Run(ctx context.Context, environment testkit.CaseContext) error {
	first, err := render(ctx, environment)
	if err != nil {
		return err
	}
	second, err := render(ctx, environment)
	if err != nil {
		return err
	}
	if string(first) != string(second) {
		return fmt.Errorf("default Helm rendering is not deterministic")
	}
	text := string(first)
	defaultRetention := map[string]int64{
		"REGISTRY_HUB_DIAGNOSTIC_COLLECTION_RETENTION_SECONDS": 2592000,
		"REGISTRY_HUB_RETRY_REQUEST_RETENTION_SECONDS":         2592000,
		"REGISTRY_HUB_DIAGNOSTIC_TRANSFER_RETENTION_SECONDS":   2592000,
		"REGISTRY_HUB_TRANSFER_EXPIRY_RETENTION_SECONDS":       2592000,
	}
	if err := assertRetentionSeconds(text, defaultRetention); err != nil {
		return err
	}
	overridden, err := renderWithNumericSettings(ctx, environment,
		"backend.diagnostics.collectionRetentionSeconds=86400",
		"backend.diagnostics.retryRequestRetentionSeconds=172800",
		"backend.diagnostics.transferRetentionSeconds=259200",
		"backend.diagnostics.transferExpiryRetentionSeconds=345600")
	if err != nil {
		return err
	}
	if err := assertRetentionSeconds(string(overridden), map[string]int64{
		"REGISTRY_HUB_DIAGNOSTIC_COLLECTION_RETENTION_SECONDS": 86400,
		"REGISTRY_HUB_RETRY_REQUEST_RETENTION_SECONDS":         172800,
		"REGISTRY_HUB_DIAGNOSTIC_TRANSFER_RETENTION_SECONDS":   259200,
		"REGISTRY_HUB_TRANSFER_EXPIRY_RETENTION_SECONDS":       345600,
	}); err != nil {
		return err
	}
	for _, expected := range []string{"kind: Job", "REGISTRY_HUB_INIT_ADMIN_AUTH", "REGISTRY_HUB_INIT_TLS", "REGISTRY_HUB_INIT_HTTP_SECRET"} {
		if !strings.Contains(text, expected) {
			return fmt.Errorf("default Helm rendering is missing %q", expected)
		}
	}
	if err := assertServiceReadinessRouting(text); err != nil {
		return err
	}
	if err := assertStorageRendering(ctx, environment, first); err != nil {
		return err
	}
	for _, name := range []string{"REGISTRY_HUB_LIMIT_CLOSURE_OBJECTS", "REGISTRY_HUB_LIMIT_CLOSURE_BYTES"} {
		if strings.Contains(text, "- name: "+name) {
			return fmt.Errorf("default Helm rendering overrides application default %s", name)
		}
	}
	for _, sensitive := range []string{"password:", "token:", "tls.key:"} {
		if strings.Contains(text, sensitive) {
			return fmt.Errorf("default Helm rendering contains a sensitive value field")
		}
	}
	if strings.Contains(text, "kind: Secret\n") {
		return fmt.Errorf("default Helm rendering must not pre-create generated Secrets")
	}
	adminExternal, err := renderWithSettings(ctx, environment, "backend.adminAuth.existingSecret=admin-probe")
	if err != nil || !strings.Contains(string(adminExternal), "admin-probe") || !strings.Contains(string(adminExternal), "REGISTRY_HUB_INIT_ADMIN_AUTH") {
		return fmt.Errorf("external management auth with internal initialization did not render")
	}
	internalExternalAdminAuto, err := renderWithSettings(ctx, environment,
		"backend.distributionAuth.existingSecret=distribution-probe",
		"registry.auth.htpasswdSecret=htpasswd-probe",
		"registry.tls.existingSecret=tls-probe",
		"registry.httpSecret.existingSecret=http-probe")
	if err != nil || !strings.Contains(string(internalExternalAdminAuto), "- name: REGISTRY_HUB_INIT_ADMIN_AUTH\n              value: \"true\"") {
		return fmt.Errorf("automatic management auth with external internal Registry settings did not render")
	}
	allExternal, err := renderWithSettings(ctx, environment,
		"backend.adminAuth.existingSecret=admin-probe",
		"backend.distributionAuth.existingSecret=distribution-probe",
		"registry.auth.htpasswdSecret=htpasswd-probe",
		"registry.tls.existingSecret=tls-probe",
		"registry.httpSecret.existingSecret=http-probe")
	if err != nil || strings.Contains(string(allExternal), "kind: Job\n") {
		return fmt.Errorf("fully external authentication and TLS rendered an initialization Job")
	}
	if err := rejectPartialExternalAuth(ctx, environment, "backend.distributionAuth.existingSecret=render-probe"); err != nil {
		return err
	}
	if err := rejectPartialExternalAuth(ctx, environment, "registry.auth.htpasswdSecret=render-probe"); err != nil {
		return err
	}
	pinnedRegistry, err := renderWithSettings(ctx, environment, "registry.image.digest=sha256:"+strings.Repeat("a", 64))
	if err != nil || strings.Count(string(pinnedRegistry), "@sha256:"+strings.Repeat("a", 64)) < 2 {
		return fmt.Errorf("registry image digest pin did not render")
	}
	digest := sha256.Sum256(first)
	return support.WriteResult(environment, map[string]any{
		"renderSHA256":                 hex.EncodeToString(digest[:]),
		"retentionSecondsAreIntegers":  true,
		"externalCombinations":         "verified",
		"closureLimitOverridesAbsent":  true,
		"adminServiceReadinessRouting": true,
		"storageRendering":             "verified",
	})
}

func assertServiceReadinessRouting(rendered string) error {
	adminService, ok := renderedServiceWithPort(rendered, "admin")
	if !ok {
		return fmt.Errorf("default Helm rendering is missing the admin Service")
	}
	if !strings.Contains(adminService, "\n  publishNotReadyAddresses: true\n") {
		return fmt.Errorf("admin Service does not publish not-ready backend endpoints")
	}
	clientService, ok := renderedServiceWithPort(rendered, "registry")
	if !ok {
		return fmt.Errorf("default Helm rendering is missing the client Service")
	}
	if strings.Contains(clientService, "\n  publishNotReadyAddresses: true\n") {
		return fmt.Errorf("client Service publishes not-ready backend endpoints")
	}
	return nil
}

func renderedServiceWithPort(rendered, portName string) (string, bool) {
	for _, document := range strings.Split(rendered, "\n---\n") {
		if strings.Contains(document, "kind: Service\n") && strings.Contains(document, "    - name: "+portName+"\n") {
			return document, true
		}
	}
	return "", false
}

func render(ctx context.Context, environment testkit.CaseContext) ([]byte, error) {
	return renderWithSettings(ctx, environment)
}

func renderWithSettings(ctx context.Context, environment testkit.CaseContext, settings ...string) ([]byte, error) {
	return renderWithSetFlag(ctx, environment, "--set-string", settings...)
}

func renderWithNumericSettings(ctx context.Context, environment testkit.CaseContext, settings ...string) ([]byte, error) {
	return renderWithSetFlag(ctx, environment, "--set-json", settings...)
}

func renderWithSetFlag(ctx context.Context, environment testkit.CaseContext, flag string, settings ...string) ([]byte, error) {
	arguments := []string{"template", defaultRenderRelease(environment), environment.ChartDir,
		"--namespace", environment.Namespace}
	for _, setting := range settings {
		arguments = append(arguments, flag, setting)
	}
	result, err := testkit.Command(ctx, "helm", arguments...)
	if err != nil {
		return nil, err
	}
	return result.Stdout, nil
}

func assertRetentionSeconds(rendered string, expected map[string]int64) error {
	for name, want := range expected {
		value, ok := renderedEnvironmentValue(rendered, name)
		if !ok {
			return fmt.Errorf("rendered backend environment is missing %s", name)
		}
		got, err := strconv.ParseInt(value, 10, 64)
		if err != nil || got != want {
			return fmt.Errorf("rendered %s value %q is not the expected base-10 integer %d", name, value, want)
		}
	}
	return nil
}

func renderedEnvironmentValue(rendered, name string) (string, bool) {
	lines := strings.Split(rendered, "\n")
	for index, line := range lines {
		if strings.TrimSpace(line) != "- name: "+name {
			continue
		}
		for _, following := range lines[index+1:] {
			valueLine := strings.TrimSpace(following)
			if strings.HasPrefix(valueLine, "- name:") {
				break
			}
			if !strings.HasPrefix(valueLine, "value:") {
				continue
			}
			value := strings.TrimSpace(strings.TrimPrefix(valueLine, "value:"))
			if strings.HasPrefix(value, "\"") && strings.HasSuffix(value, "\"") {
				unquoted, err := strconv.Unquote(value)
				if err != nil {
					return "", false
				}
				value = unquoted
			}
			return value, true
		}
	}
	return "", false
}

func rejectPartialExternalAuth(ctx context.Context, environment testkit.CaseContext, setting string) error {
	_, err := testkit.Command(ctx, "helm", "template", defaultRenderRelease(environment), environment.ChartDir,
		"--namespace", environment.Namespace, "--set-string", setting)
	if err == nil || !strings.Contains(err.Error(), "must both be empty or both reference external Secrets") {
		return fmt.Errorf("Helm did not reject the incomplete external authentication configuration")
	}
	return nil
}

func defaultRenderRelease(env testkit.CaseContext) string { return "rh-default-" + env.RunID }
