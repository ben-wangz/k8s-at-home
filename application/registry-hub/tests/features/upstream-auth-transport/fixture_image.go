package upstreamauthtransport

import (
	"crypto/sha256"
	"fmt"
	"github.com/ben-wangz/registry-hub-tests/internal/fixtureimage"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

const proxyRepository = "container-registry.internal.home.geekcity.tech:32443/registry-hub/test-upstream-fixture"

func proxyImageTag(sources map[string]string, containerfile []byte, platform string) string {
	hash := sha256.New()
	fmt.Fprintf(hash, "%s\x00%s\x00", platform, containerfile)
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

func ProxyBuildContext(repoRoot, dir, platform string) (string, error) {
	source := os.DirFS(filepath.Join(repoRoot, "application/registry-hub/tests/features/upstream-auth-transport"))
	sources, err := fixtureSources(source)
	if err != nil {
		return "", err
	}
	containerfile, err := fs.ReadFile(source, "fixture-image/Containerfile")
	if err != nil {
		return "", err
	}
	if dir != "" {
		for name, content := range sources {
			if err := fixtureimage.WriteSource(dir, name, []byte(content)); err != nil {
				return "", err
			}
		}
		if err := fixtureimage.WriteSource(dir, "Containerfile", containerfile); err != nil {
			return "", err
		}
	}
	return proxyImageTag(sources, containerfile, platform), nil
}
