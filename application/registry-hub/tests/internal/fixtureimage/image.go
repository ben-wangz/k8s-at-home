package fixtureimage

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
)

type Image struct {
	Tag         string
	BuildScript string
}

func Platform() string {
	if value := strings.TrimSpace(os.Getenv("REGISTRY_HUB_TEST_PLATFORM")); value != "" {
		return value
	}
	return "linux/amd64"
}

func (image Image) Resolve(ctx context.Context) (string, error) {
	host, path, _ := strings.Cut(image.Tag, "/")
	repo, tag, _ := strings.Cut(path, ":")
	endpoint := "https://" + host + "/v2/" + repo + "/manifests/" + tag
	return image.ResolveManifest(ctx, &http.Client{Timeout: 12 * time.Second}, endpoint)
}

func (image Image) ResolveManifest(ctx context.Context, client *http.Client, endpoint string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json")
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("environment: resolve fixture %s: %w", image.Tag, err)
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusNotFound:
		return "", fmt.Errorf("environment: fixture %s is missing; build with %s", image.Tag, image.BuildScript)
	case http.StatusOK:
	default:
		return "", fmt.Errorf("environment: resolve fixture %s: HTTP %d", image.Tag, response.StatusCode)
	}
	repo, _, _ := strings.Cut(image.Tag, ":source-")
	reference := repo + "@" + response.Header.Get("Docker-Content-Digest")
	if handoff.ImageDigest(reference) == "" {
		return "", fmt.Errorf("environment: fixture %s has an invalid manifest digest", image.Tag)
	}
	return reference, nil
}

func Match(override, current, buildScript string) (string, error) {
	if override != "" && (handoff.ImageDigest(override) == "" || handoff.ImageDigest(override) != handoff.ImageDigest(current)) {
		return "", fmt.Errorf("environment: fixture %s does not match current source image %s; build with %s", override, current, buildScript)
	}
	return current, nil
}

func WriteSource(dir, name string, contents []byte) error {
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return os.WriteFile(path, contents, 0644)
}
