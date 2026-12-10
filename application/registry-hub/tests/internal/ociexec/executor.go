package ociexec

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
	"github.com/ben-wangz/registry-hub-tests/internal/testpod"
)

const Image = "container-registry-mirror.internal.home.geekcity.tech:32443/quay.io/skopeo/stable@sha256:a585e4a3b8a045baa87c7f1b2f940d6d299ebede85ab3f2419d52d2264eefc93"
const authFile = "/auth/auth.json"

type Executor struct {
	Cluster    testpod.Cluster
	Registry   string
	Credential *testkit.BasicCredential
}

func (e Executor) name() string { return e.Cluster.Env.Release + "-external-oci-client" }

func (e Executor) spec() map[string]any {
	work := map[string]any{"name": "work", "mountPath": "/work"}
	sleep := []string{"/bin/sh", "-c", "exec sleep 7200"}
	return map[string]any{
		"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false, "activeDeadlineSeconds": 7200,
		"terminationGracePeriodSeconds": testpod.TerminationGraceSeconds,
		"containers": []map[string]any{
			{"name": "skopeo", "image": Image, "command": sleep, "volumeMounts": []map[string]any{work, {"name": "auth", "mountPath": "/auth", "readOnly": true}}},
			{"name": "files", "image": testpod.BusyboxImage, "command": sleep, "volumeMounts": []map[string]any{work}},
		},
		"volumes": []map[string]any{{"name": "work", "emptyDir": map[string]any{}}, {"name": "auth", "secret": map[string]any{"secretName": e.name(), "defaultMode": 0400}}},
	}
}

func (e Executor) ensure(ctx context.Context) error {
	pod, err := e.Cluster.Pod(ctx, e.name())
	if err != nil {
		return err
	}
	if pod == nil {
		auths := make(map[string]map[string]string)
		if e.Credential != nil {
			auths[e.Registry] = map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(e.Credential.Username + ":" + e.Credential.Password))}
		}
		auth, err := json.Marshal(map[string]any{"auths": auths})
		if err != nil {
			return err
		}
		if err := e.Cluster.Create(ctx, "Secret", e.name(), map[string]any{"immutable": true, "data": map[string][]byte{"auth.json": auth}}); err != nil {
			return err
		}
		if err := e.Cluster.Create(ctx, "Pod", e.name(), map[string]any{"spec": e.spec()}); err != nil {
			return err
		}
	} else {
		containers := testkit.Slice(testkit.Map(pod["spec"])["containers"])
		if len(containers) != 2 || testkit.Map(containers[0])["image"] != Image || testkit.Map(containers[1])["image"] != testpod.BusyboxImage {
			return fmt.Errorf("OCI helper %s does not use the expected pinned images", e.name())
		}
	}
	// Cold pulls can take several minutes because the image cache is per node.
	result, err := e.Cluster.Call(ctx, nil, "wait", "--for=condition=Ready", "pod/"+e.name(), "--timeout=15m")
	return testpod.Error("wait for OCI helper Pod", result, err)
}

func (e Executor) Pull(ctx context.Context, reference string) ([]byte, error) {
	var manifest []byte
	err := e.withWorkspace(ctx, func(dir, evidence string) error {
		if err := e.copy(ctx, evidence, "--src-authfile", authFile, "--src-tls-verify=false", "--preserve-digests", "docker://"+reference, "dir:"+dir); err != nil {
			return err
		}
		result, err := e.exec(ctx, "files", "cat", dir+"/manifest.json")
		manifest = result.Stdout
		return testpod.Error("read copied manifest", result, err)
	})
	return manifest, err
}

func (e Executor) PushArchive(ctx context.Context, archive, reference string) error {
	return e.withWorkspace(ctx, func(dir, evidence string) error {
		result, err := e.Cluster.Call(ctx, nil, "cp", "-c", "files", archive, e.name()+":"+dir+"/image.tar")
		if err != nil {
			return testpod.Error("copy image archive into OCI Pod", result, err)
		}
		return e.copy(ctx, evidence, "--dest-authfile", authFile, "--dest-tls-verify=false", "docker-archive:"+dir+"/image.tar", "docker://"+reference)
	})
}

func (e Executor) exec(ctx context.Context, container string, args ...string) (testkit.CommandResult, error) {
	return e.Cluster.Call(ctx, nil, append([]string{"exec", e.name(), "-c", container, "--"}, args...)...)
}

func (e Executor) withWorkspace(ctx context.Context, run func(work, evidence string) error) (runErr error) {
	evidence, err := os.MkdirTemp(e.Cluster.Env.OutputDir, "skopeo-")
	if err != nil {
		return err
	}
	defer func() {
		if runErr != nil {
			failureErr := os.WriteFile(filepath.Join(evidence, "failure.log"), e.redact([]byte(runErr.Error())), 0600)
			runErr = errors.Join(runErr, failureErr, e.Cluster.Capture(ctx, e.name(), evidence, e.redact))
		}
	}()
	start, cancel := context.WithTimeout(ctx, 16*time.Minute)
	err = e.ensure(start)
	cancel()
	if err != nil {
		return err
	}
	result, err := e.exec(ctx, "files", "mktemp", "-d", "/work/copy.XXXXXX")
	if err != nil {
		return testpod.Error("create OCI copy workspace", result, err)
	}
	dir := strings.TrimSpace(string(result.Stdout))
	if !strings.HasPrefix(dir, "/work/copy.") || strings.ContainsAny(strings.TrimPrefix(dir, "/work/copy."), "/\n") {
		return fmt.Errorf("OCI helper returned an invalid workspace path")
	}
	defer func() {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
		defer cancel()
		result, err := e.exec(clean, "files", "rm", "-rf", "--", dir)
		runErr = errors.Join(runErr, testpod.Error("clean OCI copy workspace", result, err))
	}()
	return run(dir, evidence)
}

type CopyError struct {
	Err    error
	Stderr string
}

func (e *CopyError) Error() string { return fmt.Sprintf("Skopeo copy: %v: %s", e.Err, e.Stderr) }
func (e *CopyError) Unwrap() error { return e.Err }

func (e Executor) copy(ctx context.Context, evidence string, args ...string) error {
	command := []string{"/usr/bin/skopeo", "--override-os=linux", "--override-arch=amd64", "copy"}
	result, err := e.exec(ctx, "skopeo", append(command, args...)...)
	stdout, stderr := e.redact(result.Stdout), e.redact(result.Stderr)
	var evidenceErr error
	for name, output := range map[string][]byte{"stdout.log": stdout, "stderr.log": stderr} {
		evidenceErr = errors.Join(evidenceErr, os.WriteFile(filepath.Join(evidence, name), output, 0600))
	}
	code := 0
	if err != nil {
		code = -1
		var status interface{ ExitCode() int }
		if errors.As(err, &status) {
			code = status.ExitCode()
		}
	}
	evidenceErr = errors.Join(evidenceErr, testkit.WriteJSONAtomic(filepath.Join(evidence, "command.json"), map[string]any{"arguments": args, "exitCode": code}))
	if err != nil {
		if len(stderr) > 3000 {
			stderr = stderr[len(stderr)-3000:]
		}
		return errors.Join(&CopyError{Err: err, Stderr: strings.TrimSpace(string(stderr))}, evidenceErr)
	}
	return evidenceErr
}

func (e Executor) redact(data []byte) []byte {
	if e.Credential == nil {
		return data
	}
	pair := e.Credential.Username + ":" + e.Credential.Password
	for _, secret := range []string{base64.StdEncoding.EncodeToString([]byte(pair)), pair, e.Credential.Password, e.Credential.Username} {
		if secret != "" {
			data = bytes.ReplaceAll(data, []byte(secret), []byte("[redacted]"))
		}
	}
	return data
}
