package testpod

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

const BusyboxImage = "container-registry-mirror.internal.home.geekcity.tech:32443/docker.io/library/busybox@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"
const fixtureLabel = "registry-hub-test-fixture"
const helperLabel = "registry-hub.io/test-helper"
const TerminationGraceSeconds = 5

// Command returns separate streams even on failure. The error contains only the exit status.
type Command func(context.Context, []byte, ...string) (testkit.CommandResult, error)

type Cluster struct {
	Env     testkit.CaseContext
	Command Command
}

func kubectl(ctx context.Context, input []byte, args ...string) (testkit.CommandResult, error) {
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return testkit.CommandResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, err
}

func (c Cluster) Call(ctx context.Context, input []byte, args ...string) (testkit.CommandResult, error) {
	if c.Env.Namespace != "develop" || c.Env.KubeContext == "" || c.Env.Fullname != c.Env.Release+"-registry-hub" || c.Env.Release == "" {
		return testkit.CommandResult{}, fmt.Errorf("invalid develop test helper context")
	}
	if err := testkit.ValidateRunID(c.Env.RunID); err != nil {
		return testkit.CommandResult{}, err
	}
	command := c.Command
	if command == nil {
		command = kubectl
	}
	return command(ctx, input, append([]string{"--context", c.Env.KubeContext, "-n", "develop"}, args...)...)
}

func (c Cluster) Metadata(name string) map[string]any {
	return map[string]any{"name": name, "namespace": "develop", "labels": map[string]string{
		"rh-test-run": c.Env.RunID, "registry-hub.io/test-id": c.Env.RunID, "registry-hub.io/instance": c.Env.Fullname,
		"registry-hub.io/managed-by": fixtureLabel, helperLabel: "true",
	}}
}

func (c Cluster) CheckOwner(metadata map[string]any, name string) bool {
	expected := c.Metadata(name)["labels"].(map[string]string)
	if metadata["name"] != name || metadata["namespace"] != "develop" {
		return false
	}
	for key, value := range expected {
		if testkit.Map(metadata["labels"])[key] != value {
			return false
		}
	}
	return true
}

func (c Cluster) Create(ctx context.Context, kind, name string, fields map[string]any) error {
	fields["apiVersion"], fields["kind"], fields["metadata"] = "v1", kind, c.Metadata(name)
	data, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	result, err := c.Call(ctx, data, "create", "-f", "-")
	if err != nil {
		if kind == "Secret" {
			return fmt.Errorf("create helper Secret %s: %w", name, err)
		}
		return Error("create "+kind+" "+name, result, err)
	}
	return nil
}

func (c Cluster) Pod(ctx context.Context, name string) (map[string]any, error) {
	result, err := c.Call(ctx, nil, "get", "pod", name, "--ignore-not-found", "-o", "json")
	if err != nil {
		return nil, Error("get Pod "+name, result, err)
	}
	if len(bytes.TrimSpace(result.Stdout)) == 0 {
		return nil, nil
	}
	var pod map[string]any
	if err := json.Unmarshal(result.Stdout, &pod); err != nil {
		return nil, err
	}
	if !c.CheckOwner(testkit.Map(pod["metadata"]), name) {
		return nil, fmt.Errorf("unexpected ownership of Pod %s", name)
	}
	return pod, nil
}

func (c Cluster) Cleanup(ctx context.Context) error {
	selector := fmt.Sprintf("registry-hub.io/test-id=%s,registry-hub.io/instance=%s,registry-hub.io/managed-by=%s,%s=true", c.Env.RunID, c.Env.Fullname, fixtureLabel, helperLabel)
	result, err := c.Call(ctx, nil, "delete", "pod,secret", "-l", selector, "--ignore-not-found", "--timeout=20s")
	return Error("clean up scenario test helpers", result, err)
}

func (c Cluster) Delete(ctx context.Context, kind, name string) error {
	result, err := c.Call(ctx, nil, "delete", kind, name, "--ignore-not-found", "--timeout=15s")
	return Error("delete "+kind+" "+name, result, err)
}

func Error(action string, result testkit.CommandResult, err error) error {
	if err == nil {
		return nil
	}
	message := strings.TrimSpace(string(result.Stderr))
	if len(message) > 2000 {
		message = message[len(message)-2000:]
	}
	if message == "" {
		return fmt.Errorf("%s: %w", action, err)
	}
	return fmt.Errorf("%s: %w: %s", action, err, message)
}

// Capture uses a separate deadline so a timed-out exec still leaves evidence.
func (c Cluster) Capture(ctx context.Context, name, dir string, redact func([]byte) []byte) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
	defer cancel()
	items := []struct {
		file string
		args []string
	}{
		{"pod.log", []string{"logs", name, "--all-containers", "--prefix", "--tail=150"}},
		{"events.log", []string{"get", "events", "--field-selector", "involvedObject.kind=Pod,involvedObject.name=" + name}},
	}
	pod, ownershipErr := c.Pod(ctx, name)
	if ownershipErr == nil && pod == nil {
		ownershipErr = fmt.Errorf("Pod %s was not found", name)
	}
	for _, item := range items {
		var result testkit.CommandResult
		err := ownershipErr
		if err == nil {
			result, err = c.Call(ctx, nil, item.args...)
		}
		output := bytes.Join([][]byte{result.Stdout, result.Stderr}, []byte("\n"))
		if err != nil {
			output = append(output, fmt.Appendf(nil, "\ncollection failed: %v\n", err)...)
		}
		if redact != nil {
			output = redact(output)
		}
		if err := os.WriteFile(filepath.Join(dir, item.file), output, 0600); err != nil {
			return err
		}
	}
	return nil
}
