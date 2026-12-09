package idlewritebudget

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases/support"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

//go:embed case.json failover.json archive.json
var metadata embed.FS

func NewIdle() (testkit.Case, error) {
	return regression("case.json", "feature-idle-write-budget", runIdle)
}
func NewFailover() (testkit.Case, error) {
	return regression("failover.json", "feature-queue-lease-failover", runFailover)
}
func NewArchive() (testkit.Case, error) {
	return regression("archive.json", "feature-diagnostic-event-archive", runArchive)
}

func regression(file, id string, run func(context.Context, testkit.CaseContext) error) (testkit.Case, error) {
	definition, raw, err := testkit.LoadDefinitionFile(metadata, file, id)
	return testkit.Case{Definition: definition, Raw: raw, Run: run}, err
}

type postgres struct{ namespace, pod string }

func openPostgres(ctx context.Context, env testkit.CaseContext) (postgres, error) {
	if env.Namespace != "develop" || env.RunID == "" || env.Fullname != env.Release+"-registry-hub" || !strings.HasPrefix(env.Release, "rh-") {
		return postgres{}, fmt.Errorf("expected a runner-owned release in develop")
	}
	name := env.Release + "-postgresql"
	sts, err := testkit.KubectlGetObject(ctx, env.Namespace, "statefulset", name)
	if err != nil {
		return postgres{}, err
	}
	if sts.UID == "" || sts.Labels["app.kubernetes.io/instance"] != env.Release || testkit.Int(testkit.Map(sts.Raw["spec"])["replicas"]) != 1 {
		return postgres{}, fmt.Errorf("unexpected PostgreSQL StatefulSet ownership or replica count")
	}
	pod, err := testkit.KubectlGetObject(ctx, env.Namespace, "pod", name+"-0")
	if err != nil {
		return postgres{}, err
	}
	if !controllerUID(pod, sts.UID) {
		return postgres{}, fmt.Errorf("PostgreSQL pod is not owned by the run's StatefulSet")
	}
	return postgres{env.Namespace, pod.Name}, nil
}

func controllerUID(object testkit.Object, uid string) bool {
	for _, owner := range testkit.Slice(testkit.Map(object.Raw["metadata"])["ownerReferences"]) {
		ref := testkit.Map(owner)
		if ref["controller"] == true && ref["uid"] == uid {
			return true
		}
	}
	return false
}

func (pg postgres) sql(ctx context.Context, sql string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	result, err := testkit.CommandInput(ctx, []byte(sql+"\n"), "kubectl", "-n", pg.namespace, "exec", "-i", "pod/"+pg.pod, "-c", "postgresql", "--", "sh", "-ec", `
 export PGPASSWORD="${POSTGRES_POSTGRES_PASSWORD:-}"
 if [ -n "${POSTGRES_POSTGRES_PASSWORD_FILE:-}" ]; then IFS= read -r PGPASSWORD < "$POSTGRES_POSTGRES_PASSWORD_FILE" || [ -n "$PGPASSWORD" ]; fi
 exec psql -XqAt -v ON_ERROR_STOP=1 -h 127.0.0.1 -U postgres -d registry_hub`)
	return strings.TrimSpace(string(result.Stdout)), err
}

func (pg postgres) read(ctx context.Context, query string, into any) error {
	result, err := pg.sql(ctx, query)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(result), into); err != nil {
		return fmt.Errorf("decode PostgreSQL evidence: %w", err)
	}
	return nil
}

func sqlLiteral(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }

func (pg postgres) object(ctx context.Context, key string, into any) error {
	return pg.read(ctx, `SELECT COALESCE((SELECT convert_from(body,'UTF8') FROM registry_hub_state_objects WHERE key=convert_to(`+sqlLiteral(key)+`,'UTF8')),'null');`, into)
}

func adminRead(ctx context.Context, client *http.Client, auth *testkit.BasicCredential, endpoint string) ([]byte, error) {
	response, err := testkit.Request(ctx, client, "GET", endpoint, nil, nil, auth)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("unexpected HTTP status %s", response.Status)
	}
	return testkit.ReadBody(response, 8<<20)
}

func retry(ctx context.Context, delay time.Duration, action func() error) error {
	for {
		err := action()
		if err == nil {
			return nil
		}
		if wait(ctx, delay) != nil {
			return fmt.Errorf("wait ended (%v): %w", ctx.Err(), err)
		}
	}
}

func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func evidence(env testkit.CaseContext, name string, data any) error {
	return testkit.WriteJSONAtomic(filepath.Join(env.OutputDir, name+".json"), data)
}

func pass(env testkit.CaseContext, details map[string]any) error {
	return support.WriteResult(env, details)
}
