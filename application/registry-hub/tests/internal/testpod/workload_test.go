package testpod

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func TestRunCapturesTerminatedPodAndDeletesOwnedHelper(t *testing.T) {
	env := testkit.CaseContext{RunID: "test", Release: "rh-min-test", Fullname: "rh-min-test-registry-hub", Namespace: "develop", KubeContext: "fixture", OutputDir: t.TempDir()}
	const name = "rh-min-test-external-init-fake"
	cluster := Cluster{Env: env}
	deleted := false
	cluster.Command = func(_ context.Context, input []byte, args ...string) (testkit.CommandResult, error) {
		t.Helper()
		if strings.Join(args[:4], " ") != "--context fixture -n develop" {
			t.Fatal(args)
		}
		args = args[4:]
		switch args[0] {
		case "run":
			var overrides map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(args[len(args)-1], "--overrides=")), &overrides); err != nil {
				t.Fatal(err)
			}
			if !cluster.CheckOwner(testkit.Map(overrides["metadata"]), name) {
				t.Fatal("unowned Pod")
			}
			spec := testkit.Map(overrides["spec"])
			if spec["restartPolicy"] != "Never" || spec["automountServiceAccountToken"] != false || spec["terminationGracePeriodSeconds"] != float64(5) {
				t.Fatal(spec)
			}
		case "get":
			if args[1] == "events" {
				return testkit.CommandResult{Stdout: []byte("event evidence")}, nil
			}
			pod, err := json.Marshal(map[string]any{"metadata": cluster.Metadata(name), "status": map[string]any{"containerStatuses": []any{map[string]any{"state": map[string]any{"terminated": map[string]any{"exitCode": 1}}}}}})
			if err != nil {
				t.Fatal(err)
			}
			return testkit.CommandResult{Stdout: pod}, nil
		case "logs":
			return testkit.CommandResult{Stdout: []byte("initializer reported controlled fault")}, nil
		case "delete":
			deleted = true
		default:
			t.Fatal(args)
		}
		return testkit.CommandResult{}, nil
	}
	exit, err := cluster.Run(t.Context(), name, BusyboxImage, map[string]any{})
	if err != nil || exit.Code != 1 || !strings.Contains(exit.Logs, "controlled fault") || !deleted {
		t.Fatalf("run exit=%+v err=%v deleted=%v", exit, err, deleted)
	}
	for _, file := range []string{"initialize.log", "events.log", "pod.log"} {
		data, err := os.ReadFile(filepath.Join(env.OutputDir, name, file))
		if err != nil || len(data) == 0 {
			t.Fatalf("%s: %v", file, err)
		}
	}
}

func TestClusterRejectsNamespaceOutsideDevelop(t *testing.T) {
	rejected := errors.New("command must not run")
	cluster := Cluster{Env: testkit.CaseContext{Namespace: "default"}, Command: func(context.Context, []byte, ...string) (testkit.CommandResult, error) {
		return testkit.CommandResult{}, rejected
	}}
	_, err := cluster.Call(t.Context(), nil, "delete", "pod", "example")
	if err == nil || errors.Is(err, rejected) {
		t.Fatalf("invalid namespace: %v", err)
	}
}
