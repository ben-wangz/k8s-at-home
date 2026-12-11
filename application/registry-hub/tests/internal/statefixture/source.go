package statefixture

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ben-wangz/registry-hub-tests/internal/fixtureimage"
)

const repository = "container-registry.internal.home.geekcity.tech:32443/registry-hub/test-state-fixture"
const BuildScript = "application/registry-hub/tests/internal/statefixture/build.sh"

func SourceTag(repoRoot, platform string) (string, error) {
	return BuildContext(repoRoot, "", platform)
}

func ResolveImage(ctx context.Context, repoRoot string) (string, error) {
	tag, err := SourceTag(repoRoot, fixtureimage.Platform())
	if err != nil {
		return "", fmt.Errorf("environment: compute state fixture tag: %w", err)
	}
	return (fixtureimage.Image{Tag: tag, BuildScript: BuildScript}).Resolve(ctx)
}

func BuildContext(repoRoot, destination, platform string) (string, error) {
	app := os.DirFS(filepath.Join(repoRoot, "application/registry-hub"))
	const recipe = "tests/internal/statefixture/Containerfile"
	paths := []string{"src/go.mod", "src/go.sum", recipe}
	err := fs.WalkDir(app, "src/internal", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("fixture source %s is not a regular file", path)
		}
		paths = append(paths, path)
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(paths)
	hash := sha256.New()
	fmt.Fprintf(hash, "%s\x00", platform)
	for _, name := range paths {
		contents, err := fs.ReadFile(app, name)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(hash, "%s\x00%x\n", name, sha256.Sum256(contents))
		if destination == "" {
			continue
		}
		output := name
		if name == recipe {
			output = "Containerfile"
		}
		if err := fixtureimage.WriteSource(destination, output, contents); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%s:source-%x", repository, hash.Sum(nil)), nil
}
