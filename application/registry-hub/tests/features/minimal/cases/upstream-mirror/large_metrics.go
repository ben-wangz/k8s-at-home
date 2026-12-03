package upstreammirror

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func requireLargeReadSource(ctx context.Context, environment testkit.CaseContext, before, after, source string) error {
	baseline, err := os.ReadFile(filepath.Join(environment.OutputDir, before+"-metrics.txt"))
	if err != nil {
		return err
	}
	initial, err := largeBlobReadCounter(string(baseline), source)
	if err != nil {
		return err
	}
	path := filepath.Join(environment.OutputDir, after+"-metrics.txt")
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		current, err := largeBlobReadCounter(string(body), source)
		if err != nil {
			return err
		}
		delta := current - initial
		switch delta {
		case 1:
			return nil
		case 0:
			// The client can finish reading before the server records the completed request.
			select {
			case <-bounded.Done():
				return fmt.Errorf("expected one %s blob GET between %s and %s, observed 0: %w", source, before, after, bounded.Err())
			case <-time.After(250 * time.Millisecond):
			}
		default:
			return fmt.Errorf("expected one %s blob GET between %s and %s, observed %.0f", source, before, after, delta)
		}
		body, err = readLatencyEvidence(bounded, environment, "/metrics")
		if err != nil {
			return err
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			return err
		}
	}
}

func largeBlobReadCounter(body, source string) (float64, error) {
	var total float64
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "registry_hub_requests_total{") || !strings.Contains(line, `operation="blob"`) || !strings.Contains(line, `method="GET"`) || !strings.Contains(line, `status="OK"`) || !strings.Contains(line, `cache_source="`+source+`"`) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return 0, fmt.Errorf("invalid blob request counter")
		}
		value, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			return 0, err
		}
		total += value
	}
	return total, nil
}
