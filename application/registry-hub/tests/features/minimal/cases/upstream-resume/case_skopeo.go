package upstreamresume

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/ben-wangz/registry-hub-tests/internal/ociexec"
	"github.com/ben-wangz/registry-hub-tests/internal/testpod"
	"net/url"
	"time"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases/support"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func verifySkopeoResume(ctx context.Context, environment testkit.CaseContext) (map[string]any, error) {
	serviceURL, err := url.Parse(environment.ClientURL)
	if err != nil || serviceURL.Scheme != "http" || serviceURL.Host == "" || serviceURL.User != nil || serviceURL.RawQuery != "" || serviceURL.Fragment != "" {
		return nil, fmt.Errorf("Registry Service URL is invalid")
	}
	// This tag belongs to the prebuilt upstream fixture and is independent of the client.
	const fixtureTag = "resume-podman"
	image := serviceURL.Host + "/github.com/" + upstreamRepository + ":" + fixtureTag
	started := time.Now()
	executor := ociexec.Executor{Cluster: testpod.Cluster{Env: environment}}
	data, err := executor.Pull(ctx, image)
	if err != nil {
		return nil, fmt.Errorf("Skopeo pull through Registry Service failed: %w", err)
	}
	expected, digest := support.BuildResumeLayerFixture("podman")
	var manifest struct {
		Layers []struct {
			Digest string `json:"digest"`
			Size   int    `json:"size"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, err
	}
	if len(manifest.Layers) != 1 || manifest.Layers[0].Digest != digest || manifest.Layers[0].Size != len(expected) {
		return nil, fmt.Errorf("Skopeo pulled manifest does not contain the expected resume fixture layer %s (%d bytes)", digest, len(expected))
	}
	lines, err := fixtureLines(ctx, environment, fixtureTag, started)
	if err != nil {
		return nil, err
	}
	offsets := fixtureRangeOffsets(lines)
	partialResponses := countFixtureStatus(lines, "status=206")
	sent := fixtureSentBytes(lines)
	if !equalOffsets(offsets, []int64{1 << 20}) || partialResponses != 1 || sent != int64(len(expected)) {
		return nil, fmt.Errorf("Skopeo fixture did not complete through a single resumed Range: offsets=%v responses=%d sent=%d expected=%d", offsets, partialResponses, sent, len(expected))
	}
	return map[string]any{
		"image": image, "digest": digest, "size": len(expected),
		"rangeOffsets": offsets, "partialResponses": partialResponses, "transmittedBytes": sent, "skopeoStorageIsolated": true,
	}, nil
}
