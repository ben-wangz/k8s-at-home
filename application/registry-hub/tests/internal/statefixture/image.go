package statefixture

import (
	"fmt"
	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func Image(env testkit.CaseContext) (string, error) {
	if handoff.ImageDigest(env.StateFixtureImage) == "" {
		return "", fmt.Errorf("environment: provide the prebuilt state fixture with dispatch --state-fixture-image")
	}
	return env.StateFixtureImage, nil
}
