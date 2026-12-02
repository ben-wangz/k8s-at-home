package statepostgres

import (
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases/support"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

//go:embed case.json
var metadata embed.FS

func New() (testkit.Case, error) {
	definition, raw, err := testkit.LoadDefinition(metadata, "feature-state-postgres")
	return testkit.Case{Definition: definition, Raw: raw, Run: Run}, err
}

func Run(ctx context.Context, env testkit.CaseContext) error {
	name := env.Release + "-postgresql"
	sts, err := testkit.KubectlGetObject(ctx, env.Namespace, "statefulset", name)
	if err != nil {
		return err
	}
	if sts.UID == "" || sts.Labels["app.kubernetes.io/instance"] != env.Release || testkit.Int(testkit.Map(sts.Raw["spec"])["replicas"]) != 1 {
		return fmt.Errorf("expected one replica of the run's PostgreSQL StatefulSet")
	}
	backend, err := testkit.KubectlGet(ctx, env.Namespace, "deployment", env.Fullname)
	if err != nil {
		return err
	}
	if err := verifySecretReference(ctx, env, backend, sts.Raw, name); err != nil {
		return err
	}
	fixture := env.DependencyResults["upstream-persistence-fixture"]
	taskID, err := support.DetailString(fixture, "solidifiedTaskID")
	if err != nil {
		return err
	}
	digest, err := support.DetailString(fixture, "successfulManifestDigest")
	if err != nil {
		return err
	}
	if err := support.ReadSolidifiedTask(ctx, env, taskID, digest); err != nil {
		return err
	}
	if err := testkit.RestartDeployment(ctx, env.Namespace, env.Fullname); err != nil {
		return err
	}
	if err := support.WaitStorageHTTPStatus(ctx, env.AdminURL+"/readyz", http.StatusOK); err != nil {
		return err
	}
	if err := support.ReadSolidifiedTask(ctx, env, taskID, digest); err != nil {
		return fmt.Errorf("read task after backend restart: %w", err)
	}
	if err := exerciseDatabaseOutage(ctx, env, sts); err != nil {
		return err
	}
	if err := support.ReadSolidifiedTask(ctx, env, taskID, digest); err != nil {
		return fmt.Errorf("read task after PostgreSQL recovery: %w", err)
	}
	return support.WriteResult(env, map[string]any{
		"taskID": taskID, "manifestDigest": digest, "postgresSecret": name,
		"backendRestarted": true, "readiness": []int{http.StatusOK, http.StatusServiceUnavailable, http.StatusOK},
	})
}

func verifySecretReference(ctx context.Context, env testkit.CaseContext, backend, postgres map[string]any, name string) error {
	backendContainer := support.NamedItem(support.PodSpec(backend)["containers"], "backend")
	postgresContainer := support.NamedItem(support.PodSpec(postgres)["containers"], "postgresql")
	backendEnv := backendContainer["env"]
	if support.NamedItem(backendEnv, "REGISTRY_HUB_STATE_BACKEND")["value"] != "postgres" ||
		support.NamedItem(backendEnv, "PGHOST")["value"] != name ||
		support.NamedItem(backendEnv, "PGUSER")["value"] != "registry_hub" ||
		support.NamedItem(backendEnv, "PGDATABASE")["value"] != "registry_hub" {
		return fmt.Errorf("backend PostgreSQL connection settings do not match the dependency")
	}
	password := support.NamedItem(backendEnv, "PGPASSWORD")
	ref := testkit.Map(testkit.Map(password["valueFrom"])["secretKeyRef"])
	if password["value"] != nil || ref["name"] != name || ref["key"] != "password" {
		return fmt.Errorf("backend did not reference the bundled PostgreSQL password")
	}
	secret, err := testkit.KubectlGetObject(ctx, env.Namespace, "secret", name)
	if err != nil {
		return err
	}
	passwordBytes, err := base64.StdEncoding.DecodeString(testkit.String(secret.Data["password"]))
	if err != nil || secret.Labels["app.kubernetes.io/instance"] != env.Release || len(passwordBytes) == 0 {
		return fmt.Errorf("bundled PostgreSQL Secret does not contain the application password")
	}
	passwordFile := support.NamedItem(postgresContainer["env"], "POSTGRES_PASSWORD_FILE")
	volume := support.NamedItem(support.PodSpec(postgres)["volumes"], "postgresql-password")
	if passwordFile["value"] != "/opt/bitnami/postgresql/secrets/password" ||
		testkit.Map(volume["secret"])["secretName"] != name {
		return fmt.Errorf("PostgreSQL primary did not mount the same application password Secret")
	}
	return nil
}

func exerciseDatabaseOutage(ctx context.Context, env testkit.CaseContext, sts testkit.Object) (runErr error) {
	name := sts.Name
	readyURL := env.AdminURL + "/readyz"
	if err := support.WaitStorageHTTPStatus(ctx, readyURL, http.StatusOK); err != nil {
		return err
	}
	scale := func(ctx context.Context, replicas, current int) error {
		patch, err := json.Marshal([]map[string]any{
			{"op": "test", "path": "/metadata/uid", "value": sts.UID},
			{"op": "test", "path": "/spec/replicas", "value": current},
			{"op": "replace", "path": "/spec/replicas", "value": replicas},
		})
		if err != nil {
			return err
		}
		_, err = testkit.Command(ctx, "kubectl", "-n", env.Namespace, "patch", "statefulset/"+name, "--type=json", "-p", string(patch))
		return err
	}
	if err := scale(ctx, 0, 1); err != nil {
		return err
	}
	restored := false
	defer func() {
		if !restored {
			restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			runErr = errors.Join(runErr, scale(restore, 1, 0))
		}
	}()
	if _, err := testkit.Command(ctx, "kubectl", "-n", env.Namespace, "wait", "--for=delete",
		"pod/"+name+"-0", "--timeout=90s"); err != nil && !testkit.IsNotFound(err) {
		return err
	}
	if err := support.WaitStorageHTTPStatus(ctx, readyURL, http.StatusServiceUnavailable); err != nil {
		return err
	}
	if err := scale(ctx, 1, 0); err != nil {
		return err
	}
	restored = true
	if _, err := testkit.Command(ctx, "kubectl", "-n", env.Namespace, "rollout", "status", "statefulset/"+name, "--timeout=5m"); err != nil {
		return err
	}
	return support.WaitStorageHTTPStatus(ctx, readyURL, http.StatusOK)
}
