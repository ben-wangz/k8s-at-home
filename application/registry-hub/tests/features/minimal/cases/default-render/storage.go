package defaultrender

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases/support"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
	"gopkg.in/yaml.v3"
)

type storageManifests map[string]map[string]any

var dataVolumes = []struct {
	workload  string
	container string
	volume    string
	claim     string
	values    string
}{
	{"", "backend", "backend-data", "-backend", "backend.persistence"},
	{"", "backend", "state-db", "-state", "storage.state.sqlite"},
	{"-registry", "registry", "registry-data", "-registry", "registry.storage.filesystem"},
}

func assertStorageRendering(ctx context.Context, env testkit.CaseContext, defaults []byte) error {
	manifests, err := decodeStorageManifests(defaults)
	if err != nil {
		return err
	}
	fullname := defaultRenderRelease(env) + "-registry-hub"
	if err := assertDataVolumes(manifests, fullname, 7, false); err != nil {
		return fmt.Errorf("default PVCs: %w", err)
	}
	for _, volume := range dataVolumes {
		if _, ok := claimSpec(manifests, fullname+volume.claim)["storageClassName"]; ok {
			return fmt.Errorf("default PVC %s should defer to the cluster StorageClass", volume.claim)
		}
	}
	for enabled := range 8 {
		settings := make([]string, 0, len(dataVolumes))
		for i, volume := range dataVolumes {
			settings = append(settings, volume.values+".enabled="+strconv.FormatBool(enabled&(1<<i) != 0))
		}
		manifests, err := renderStorage(ctx, env, "--set-json", settings...)
		if err != nil {
			return err
		}
		if err := assertDataVolumes(manifests, fullname, enabled, false); err != nil {
			return fmt.Errorf("PVC combination %03b: %w", enabled, err)
		}
	}
	if err := assertClaimsAndClasses(ctx, env, fullname); err != nil {
		return err
	}
	return assertPostgresSecrets(ctx, env, fullname)
}

func assertDataVolumes(manifests storageManifests, fullname string, enabled int, external bool) error {
	for i, volume := range dataVolumes {
		spec := support.PodSpec(manifests["Deployment/"+fullname+volume.workload])
		container := support.NamedItem(spec["containers"], volume.container)
		mount := support.NamedItem(container["volumeMounts"], volume.volume)
		if testkit.String(mount["mountPath"]) == "" {
			return fmt.Errorf("%s is not mounted by %s", volume.volume, volume.container)
		}
		actual := support.NamedItem(spec["volumes"], volume.volume)
		claimName := testkit.String(testkit.Map(actual["persistentVolumeClaim"])["claimName"])
		_, emptyDir := actual["emptyDir"]
		name := fullname + volume.claim
		created := manifests["PersistentVolumeClaim/"+name] != nil
		if enabled&(1<<i) == 0 {
			if !emptyDir || claimName != "" || created {
				return fmt.Errorf("%s should use emptyDir", volume.volume)
			}
			continue
		}
		if external {
			name = "existing" + volume.claim
		}
		if emptyDir || claimName != name || created == external {
			return fmt.Errorf("%s should reference PVC %s with chart ownership %t", volume.volume, name, !external)
		}
	}
	return nil
}

func assertClaimsAndClasses(ctx context.Context, env testkit.CaseContext, fullname string) error {
	classes, err := renderStorage(ctx, env, "--set-string", "global.defaultStorageClass=fallback-probe",
		"backend.persistence.storageClass=backend-probe", "storage.state.sqlite.storageClass=-")
	if err != nil {
		return err
	}
	for suffix, want := range map[string]string{"-backend": "backend-probe", "-state": "", "-registry": "fallback-probe"} {
		if claimSpec(classes, fullname+suffix)["storageClassName"] != want {
			return fmt.Errorf("PVC %s did not render StorageClass %q", suffix, want)
		}
	}
	claims, err := renderStorage(ctx, env, "--set-string", "global.storageClass=global-probe",
		"backend.persistence.storageClass=backend-probe")
	if err != nil {
		return err
	}
	for _, volume := range dataVolumes {
		if claimSpec(claims, fullname+volume.claim)["storageClassName"] != "global-probe" {
			return fmt.Errorf("PVC %s did not honor global.storageClass", volume.claim)
		}
	}
	existing, err := renderStorage(ctx, env, "--set-string", "backend.persistence.existingClaim=existing-backend",
		"storage.state.sqlite.existingClaim=existing-state", "registry.storage.filesystem.existingClaim=existing-registry")
	if err != nil {
		return err
	}
	return assertDataVolumes(existing, fullname, 7, true)
}

func assertPostgresSecrets(ctx context.Context, env testkit.CaseContext, fullname string) error {
	postgres := defaultRenderRelease(env) + "-postgresql"
	bundled, err := renderStorage(ctx, env, "--set-json", "storage.state.backend="+strconv.Quote("postgres"), "postgresql.enabled=true")
	if err != nil {
		return err
	}
	values := backendEnvironment(bundled, fullname)
	if bundled["StatefulSet/"+postgres] == nil || bundled["Service/"+postgres] == nil ||
		bundled["Secret/"+postgres] == nil || support.NamedItem(values, "PGHOST")["value"] != postgres ||
		!referencesSecret(values, "PGPASSWORD", postgres, "password") || claimSpec(bundled, fullname+"-state") != nil {
		return fmt.Errorf("bundled PostgreSQL did not render its database and Secret wiring")
	}
	external, err := renderStorage(ctx, env, "--set-string", "storage.state.backend=postgres",
		"storage.state.postgres.dsnSecret=external-database", "storage.state.postgres.dsnKey=connection")
	if err != nil {
		return err
	}
	if external["StatefulSet/"+postgres] != nil || external["Secret/external-database"] != nil ||
		!referencesSecret(backendEnvironment(external, fullname), "REGISTRY_HUB_STATE_POSTGRES_DSN", "external-database", "connection") {
		return fmt.Errorf("external PostgreSQL did not reference the supplied DSN Secret")
	}
	return nil
}

func referencesSecret(values any, variable, name, key string) bool {
	item := support.NamedItem(values, variable)
	ref := testkit.Map(testkit.Map(item["valueFrom"])["secretKeyRef"])
	return item["value"] == nil && ref["name"] == name && ref["key"] == key
}

func claimSpec(manifests storageManifests, claim string) map[string]any {
	spec, _ := manifests["PersistentVolumeClaim/"+claim]["spec"].(map[string]any)
	return spec
}

func backendEnvironment(manifests storageManifests, fullname string) any {
	spec := support.PodSpec(manifests["Deployment/"+fullname])
	return support.NamedItem(spec["containers"], "backend")["env"]
}

func renderStorage(ctx context.Context, env testkit.CaseContext, flag string, settings ...string) (storageManifests, error) {
	rendered, err := renderWithSetFlag(ctx, env, flag, settings...)
	if err != nil {
		return nil, err
	}
	return decodeStorageManifests(rendered)
}

func decodeStorageManifests(rendered []byte) (storageManifests, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(rendered))
	manifests := make(storageManifests)
	for {
		var object map[string]any
		if err := decoder.Decode(&object); errors.Is(err, io.EOF) {
			return manifests, nil
		} else if err != nil {
			return nil, fmt.Errorf("decode Helm manifest: %w", err)
		}
		if object != nil {
			name := testkit.String(testkit.Map(object["metadata"])["name"])
			manifests[testkit.String(object["kind"])+"/"+name] = object
		}
	}
}
