package podmanpull

import (
	"context"
	"embed"
	"fmt"
	"github.com/ben-wangz/registry-hub-tests/internal/ociexec"
	"github.com/ben-wangz/registry-hub-tests/internal/testpod"
	"net/url"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases/support"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

//go:embed case.json
var metadata embed.FS

const (
	upstreamImage               = "ghcr.nju.edu.cn/oras-project/oras"
	upstreamTag                 = "v1.2.3"
	upstreamIndexDigest         = "sha256:63266a046d1cf5ebebb1461733ed7548148f122e0d422096e177cfa70b521cb1"
	upstreamAMD64ManifestDigest = "sha256:60acaf26092935c452436c865ede9ad8dcd181b6feff961eac8af05311e64ad8"
)

type pullReference struct {
	name      string
	reference string
}

func New() (testkit.Case, error) {
	definition, raw, err := testkit.LoadDefinition(metadata, "podman-upstream-pull")
	if err != nil {
		return testkit.Case{}, err
	}
	return testkit.Case{Definition: definition, Raw: raw, Run: Run}, nil
}

func Run(ctx context.Context, environment testkit.CaseContext) error {
	serviceURL, err := url.Parse(environment.ClientURL)
	if err != nil || serviceURL.Scheme != "http" || serviceURL.Host == "" || serviceURL.User != nil ||
		serviceURL.RawQuery != "" || serviceURL.Fragment != "" || serviceURL.Path != "" && serviceURL.Path != "/" {
		return fmt.Errorf("client Registry Service URL is invalid")
	}

	executor := ociexec.Executor{Cluster: testpod.Cluster{Env: environment}}
	callbackIP, err := testpod.CallbackIP()
	if err != nil {
		return err
	}

	serviceImage := serviceURL.Host + "/" + upstreamImage
	pulls := []pullReference{
		{name: "tag", reference: serviceImage + ":" + upstreamTag},
		{name: "index-digest", reference: serviceImage + "@" + upstreamIndexDigest},
		{name: "platform-digest", reference: serviceImage + "@" + upstreamAMD64ManifestDigest},
	}
	results := make([]map[string]string, 0, len(pulls))
	for _, pull := range pulls {
		manifest, err := executor.Pull(ctx, pull.reference)
		if err != nil {
			return fmt.Errorf("Skopeo pull by %s %s: %w", pull.name, pull.reference, err)
		}
		got := support.Digest(manifest)
		if got != upstreamAMD64ManifestDigest {
			return fmt.Errorf("Skopeo pull by %s selected manifest %s, expected %s", pull.name, support.Digest(manifest), upstreamAMD64ManifestDigest)
		}
		results = append(results, map[string]string{"mode": pull.name, "reference": pull.reference, "selectedManifestDigest": upstreamAMD64ManifestDigest})
	}
	if err := verifyCorruptLayerRejection(ctx, callbackIP, executor.Pull); err != nil {
		return err
	}

	return support.WriteResult(environment, map[string]any{
		"image":                  upstreamImage,
		"tag":                    upstreamTag,
		"indexDigest":            upstreamIndexDigest,
		"platform":               "linux/amd64",
		"platformManifestDigest": upstreamAMD64ManifestDigest,
		"pulls":                  results,
		"corruptLayerRejected":   true,
		"skopeoStorageIsolated":  true,
	})
}
