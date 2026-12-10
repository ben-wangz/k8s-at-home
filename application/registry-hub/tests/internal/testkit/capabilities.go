package testkit

import "fmt"

type Capability string

const (
	RequiresContainerClient    Capability = "container-client"
	RequiresPodCallback        Capability = "pod-callback"
	RequiresUpstreamFixture    Capability = "upstream-fixture-image"
	RequiresLegacyFixtureBuild Capability = "legacy-fixture-build"
)

func ValidateCapabilities(capabilities []Capability) error {
	seen := make(map[Capability]bool, len(capabilities))
	for _, capability := range capabilities {
		switch capability {
		case RequiresContainerClient, RequiresPodCallback, RequiresUpstreamFixture, RequiresLegacyFixtureBuild:
		default:
			return fmt.Errorf("unknown required capability %q", capability)
		}
		if seen[capability] {
			return fmt.Errorf("duplicate required capability %q", capability)
		}
		seen[capability] = true
	}
	return nil
}
