package ociexec

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
	"github.com/ben-wangz/registry-hub-tests/internal/testpod"
)

func TestExecutorCopiesAndPreservesFailureEvidence(t *testing.T) {
	env := testkit.CaseContext{RunID: "t1", Release: "rh-min-t1", Fullname: "rh-min-t1-registry-hub", Namespace: "develop", KubeContext: "fake", OutputDir: t.TempDir()}
	credential := &testkit.BasicCredential{Username: "fixture-user", Password: "fixture-password"}
	auth := base64.StdEncoding.EncodeToString([]byte(credential.Username + ":" + credential.Password))
	failure := errors.New("exit status 1")
	var pod []byte
	var secrets, workspaces, checks, removals int
	command := func(ctx context.Context, input []byte, args ...string) (testkit.CommandResult, error) {
		t.Helper()
		if strings.Join(args[:4], " ") != "--context fake -n develop" {
			t.Fatalf("unexpected scope: %v", args)
		}
		args = args[4:]
		joined := strings.Join(args, " ")
		for _, value := range []string{credential.Username, credential.Password, auth} {
			if strings.Contains(joined, value) {
				t.Fatalf("credential in arguments: %v", args)
			}
		}
		switch {
		case strings.HasPrefix(joined, "get pod "):
			return testkit.CommandResult{Stdout: pod}, nil
		case joined == "create -f -":
			var object map[string]any
			if err := json.Unmarshal(input, &object); err != nil {
				t.Fatal(err)
			}
			if object["kind"] == "Secret" {
				secrets++
				data := testkit.String(testkit.Map(object["data"])["auth.json"])
				decoded, err := base64.StdEncoding.DecodeString(data)
				if err != nil || !strings.Contains(string(decoded), auth) || object["immutable"] != true {
					t.Fatal("expected immutable auth file Secret")
				}
			} else {
				if testkit.Map(object["spec"])["terminationGracePeriodSeconds"] != float64(5) {
					t.Fatal("expected a five-second OCI helper termination grace")
				}
				pod = input
			}
		case strings.HasPrefix(joined, "wait --for=condition=Ready"):
			deadline, ok := ctx.Deadline()
			if !strings.HasSuffix(joined, " --timeout=15m") || !ok || time.Until(deadline) <= 15*time.Minute {
				t.Fatalf("expected a full 15m readiness wait, got %q with deadline %v", joined, deadline)
			}
		case strings.Contains(joined, "mktemp -d"):
			workspaces++
			return testkit.CommandResult{Stdout: []byte("/work/copy.aBc123\n")}, nil
		case strings.Contains(joined, "skopeo --override-os=linux --override-arch=amd64 copy"):
			checks++
			if !strings.Contains(joined, "--src-authfile /auth/auth.json") || !strings.Contains(joined, "--preserve-digests") {
				t.Fatal(joined)
			}
			if checks == 2 {
				return testkit.CommandResult{Stdout: []byte(auth), Stderr: []byte("copy failed for " + credential.Password)}, failure
			}
		case strings.Contains(joined, "cat /work/copy."):
			return testkit.CommandResult{Stdout: []byte("manifest")}, nil
		case strings.Contains(joined, "rm -rf -- /work/copy."):
			removals++
		case strings.HasPrefix(joined, "logs "), strings.HasPrefix(joined, "get events "):
			return testkit.CommandResult{Stdout: []byte("cluster evidence " + credential.Username)}, nil
		default:
			t.Fatalf("unexpected command: %v", args)
		}
		return testkit.CommandResult{}, nil
	}
	e := Executor{Cluster: testpod.Cluster{Env: env, Command: command}, Registry: "registry:5000", Credential: credential}
	got, err := e.Pull(context.Background(), "registry:5000/image:tag")
	if err != nil || string(got) != "manifest" {
		t.Fatalf("Pull = %q, %v", got, err)
	}
	_, err = e.Pull(context.Background(), "registry:5000/image:tag")
	var copyErr *CopyError
	if !errors.As(err, &copyErr) || !errors.Is(err, failure) || !strings.Contains(copyErr.Stderr, "[redacted]") {
		t.Fatalf("failed pull = %v", err)
	}
	if secrets != 1 || workspaces != 2 || checks != 2 || removals != 2 {
		t.Fatalf("secrets=%d workspaces=%d copies=%d cleanup=%d", secrets, workspaces, checks, removals)
	}
	outputs, err := filepath.Glob(filepath.Join(env.OutputDir, "*", "events.log"))
	if err != nil || len(outputs) != 1 {
		t.Fatalf("failure evidence paths = %v, %v", outputs, err)
	}
	for _, file := range []string{"events.log", "pod.log", "stdout.log", "stderr.log", "command.json"} {
		data, err := os.ReadFile(filepath.Join(filepath.Dir(outputs[0]), file))
		if err != nil || len(data) == 0 {
			t.Fatalf("read %s: %v", file, err)
		}
		for _, secret := range []string{credential.Username, credential.Password, auth} {
			if strings.Contains(string(data), secret) {
				t.Fatalf("credential in %s", file)
			}
		}
	}
}
