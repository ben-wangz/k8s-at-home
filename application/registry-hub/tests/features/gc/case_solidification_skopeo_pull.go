package gc

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases/support"
	"github.com/ben-wangz/registry-hub-tests/internal/ociexec"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
	"github.com/ben-wangz/registry-hub-tests/internal/testpod"
)

func skopeoPullPinnedImage(ctx context.Context, env testkit.CaseContext, credential *testkit.BasicCredential, repository, digest string) (map[string]any, error) {
	if credential == nil || credential.Username == "" || credential.Password == "" || !strings.HasPrefix(digest, "sha256:") {
		return nil, fmt.Errorf("pinned repull lacks a writer credential or manifest digest")
	}
	registryURL, err := url.Parse(env.ClientURL)
	if err != nil || registryURL.Host == "" || registryURL.User != nil || registryURL.RawQuery != "" || registryURL.Fragment != "" {
		return nil, fmt.Errorf("Registry Service URL is invalid for Skopeo repull")
	}
	image := strings.TrimRight(registryURL.Host+registryURL.EscapedPath(), "/") + "/" + repository + "@" + digest
	executor := ociexec.Executor{Cluster: testpod.Cluster{Env: env}, Registry: registryURL.Host, Credential: credential}
	manifest, err := executor.Pull(ctx, image)
	if err != nil {
		return nil, fmt.Errorf("clean Skopeo pull of %s failed: %w", image, err)
	}
	if got := support.Digest(manifest); got != digest {
		return nil, fmt.Errorf("Skopeo pulled manifest %s, expected %s", got, digest)
	}
	return map[string]any{"image": image, "manifestDigest": digest, "storageIsolated": true}, nil
}
