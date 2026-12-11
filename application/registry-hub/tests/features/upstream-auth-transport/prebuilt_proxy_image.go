package upstreamauthtransport

import (
	"context"
	"fmt"
	"net/http"

	"github.com/ben-wangz/registry-hub-tests/internal/fixtureimage"
)

const BuildScript = "application/registry-hub/tests/features/upstream-auth-transport/fixture-image/build.sh"

func ResolveProxyImage(ctx context.Context, repoRoot string) (string, error) {
	tag, err := ProxyBuildContext(repoRoot, "", fixtureimage.Platform())
	if err != nil {
		return "", fmt.Errorf("environment: compute upstream fixture tag: %w", err)
	}
	return (fixtureimage.Image{Tag: tag, BuildScript: BuildScript}).Resolve(ctx)
}

func resolveProxyManifest(ctx context.Context, client *http.Client, endpoint, tag string) (string, error) {
	return (fixtureimage.Image{Tag: tag, BuildScript: BuildScript}).ResolveManifest(ctx, client, endpoint)
}
