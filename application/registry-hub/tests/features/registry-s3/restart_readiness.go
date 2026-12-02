package registrys3

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases/support"
)

func waitForRestartedRegistry(ctx context.Context, registry *support.RegistryClient, repository, reference, digest string) error {
	readyCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	headers := map[string]string{"Accept": support.OCIManifestMediaType}
	for {
		attempt, stop := context.WithTimeout(readyCtx, 3*time.Second)
		response, err := registry.Head(attempt, repository, "/manifests/"+reference, headers)
		if err == nil {
			response.Body.Close()
		}
		stop()
		if err == nil {
			switch response.StatusCode {
			case http.StatusOK:
				if actual := response.Header.Get("Docker-Content-Digest"); !strings.EqualFold(actual, digest) {
					return fmt.Errorf("registry restart manifest digest was %q, expected %q", actual, digest)
				}
				return nil
			case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
				err = fmt.Errorf("manifest HEAD returned %s", response.Status)
			default:
				return fmt.Errorf("manifest HEAD after registry restart returned %s", response.Status)
			}
		}
		select {
		case <-readyCtx.Done():
			return fmt.Errorf("registry route did not recover after rollout: %w (last attempt: %v)", readyCtx.Err(), err)
		case <-time.After(250 * time.Millisecond):
		}
	}
}
