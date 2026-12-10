package upstreamauthtransport

import (
	"crypto/sha256"
	"fmt"
	"os"
	"sort"
	"strings"
)

const proxyRepository = "container-registry.internal.home.geekcity.tech:32443/registry-hub/test-upstream-fixture"

func proxyImageTag(sources map[string]string, containerfile []byte, platform string) string {
	hash := sha256.New()
	fmt.Fprintf(hash, "%s\x00%s\x00%s\x00", proxyImage, platform, containerfile)
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(hash, "%s\x00%s\x00", name, sources[name])
	}
	return fmt.Sprintf("%s:source-%x", proxyRepository, hash.Sum(nil))
}

func proxyImagePlatform() string {
	platform := strings.TrimSpace(os.Getenv("REGISTRY_HUB_TEST_PLATFORM"))
	if platform == "" {
		platform = "linux/amd64"
	}
	return platform
}
