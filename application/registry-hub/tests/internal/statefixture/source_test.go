package statefixture

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ben-wangz/registry-hub-tests/internal/fixtureimage"
)

func TestSourceTag(t *testing.T) {
	root := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := fixtureimage.WriteSource(root, "application/registry-hub/"+name, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"src/go.mod", "src/go.sum", "src/internal/p/data", "tests/internal/statefixture/Containerfile"} {
		write(name, name)
	}
	tag := func(platform string) string {
		t.Helper()
		got, err := SourceTag(root, platform)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	first := tag("linux/amd64")
	write("src/internal/p/skip_test.go", "ignored")
	if got := tag("linux/amd64"); got != first {
		t.Fatalf("test-only change affected %s", got)
	}
	if got := tag("linux/arm64"); got == first {
		t.Fatal("platform did not affect tag")
	}
	write("src/internal/p/data", "changed")
	if got := tag("linux/amd64"); got == first {
		t.Fatal("source change did not affect tag")
	}
}

func TestMissingAndMismatchedFixture(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	image := fixtureimage.Image{Tag: repository + ":source-sample", BuildScript: BuildScript}
	_, missing := image.ResolveManifest(t.Context(), server.Client(), server.URL)
	_, mismatch := fixtureimage.Match(repository+"@sha256:"+strings.Repeat("a", 64), repository+"@sha256:"+strings.Repeat("b", 64), BuildScript)
	for _, err := range []error{missing, mismatch} {
		if err == nil || !strings.HasPrefix(err.Error(), "environment:") || !strings.Contains(err.Error(), BuildScript) {
			t.Fatalf("unexpected error: %v", err)
		}
	}
}
