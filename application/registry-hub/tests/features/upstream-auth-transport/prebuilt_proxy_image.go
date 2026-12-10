package upstreamauthtransport

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func ResolveProxyImage(ctx context.Context) (string, error) {
	sources, err := FixtureSources()
	if err != nil {
		return "", err
	}
	containerfile, err := assets.ReadFile("fixture-image/Containerfile")
	if err != nil {
		return "", err
	}
	tag := proxyImageTag(sources, containerfile, proxyImagePlatform())
	registry, repository, _ := strings.Cut(proxyRepository, "/")
	endpoint := "https://" + registry + "/v2/" + repository + "/manifests/" + strings.TrimPrefix(tag, proxyRepository+":")
	return resolveProxyManifest(ctx, &http.Client{Timeout: 12 * time.Second}, endpoint, tag)
}

func resolveProxyManifest(ctx context.Context, client *http.Client, endpoint, tag string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json")
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("resolve prebuilt upstream fixture %s: %w", tag, err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("prebuilt upstream fixture %s is missing: produce the source-matched image before running tests", tag)
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("resolve prebuilt upstream fixture %s: HTTP %d", tag, response.StatusCode)
	}
	digest := response.Header.Get("Docker-Content-Digest")
	hash, ok := strings.CutPrefix(digest, "sha256:")
	if _, err := hex.DecodeString(hash); !ok || len(hash) != 64 || err != nil || hash != strings.ToLower(hash) {
		return "", fmt.Errorf("prebuilt upstream fixture %s has an invalid manifest digest", tag)
	}
	repository, _, _ := strings.Cut(tag, ":source-")
	return repository + "@" + digest, nil
}
