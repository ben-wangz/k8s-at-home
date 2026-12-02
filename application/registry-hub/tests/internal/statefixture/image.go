package statefixture

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func Build(ctx context.Context, env testkit.CaseContext) (string, error) {
	app := filepath.Dir(env.ChartDir)
	platform := strings.TrimSpace(os.Getenv("REGISTRY_HUB_TEST_PLATFORM"))
	if platform == "" {
		platform = "linux/amd64"
	}
	builder := strings.TrimSpace(os.Getenv("REGISTRY_HUB_TEST_GO_IMAGE"))
	if builder == "" {
		builder = "container-registry-mirror.internal.home.geekcity.tech:32443/docker.io/library/golang:1.26-alpine"
	}
	goProxy := strings.TrimSpace(os.Getenv("REGISTRY_HUB_TEST_GOPROXY"))
	if goProxy == "" {
		goProxy = "https://goproxy.cn,direct"
	}
	const repository = "container-registry.internal.home.geekcity.tech:32443/registry-hub/test-state-fixture"
	tag := repository + ":" + env.RunID
	directory, err := os.MkdirTemp(env.StateDir, "state-fixture-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(directory)
	digestPath := filepath.Join(directory, "digest")
	err = testkit.RunPhase(env, "state-fixture-image", func() error {
		containerfile := filepath.Join(app, "tests", "internal", "statefixture", "Containerfile")
		if _, err := testkit.Command(ctx, "podman", "build", "--platform", platform,
			"--build-arg", "GO_IMAGE="+builder, "--build-arg", "GOPROXY="+goProxy,
			"--file", containerfile, "--tag", tag, app); err != nil {
			return err
		}
		_, err := testkit.Command(ctx, "podman", "push", "--digestfile", digestPath, tag)
		return err
	})
	if err != nil {
		return "", err
	}
	content, err := os.ReadFile(digestPath)
	if err != nil {
		return "", err
	}
	digest := strings.TrimSpace(string(content))
	if sum, ok := strings.CutPrefix(digest, "sha256:"); !ok || len(sum) != 64 {
		return "", fmt.Errorf("invalid state fixture image digest")
	} else if _, err := hex.DecodeString(sum); err != nil {
		return "", fmt.Errorf("invalid state fixture image digest: %w", err)
	}
	return repository + "@" + digest, nil
}
