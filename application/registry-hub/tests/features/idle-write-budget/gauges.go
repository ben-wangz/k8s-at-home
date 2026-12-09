package idlewritebudget

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

const metricsKey = "background/v1/metrics-snapshot.json"

type metricSpec struct {
	name, label string
	expected    map[string]float64
}
type metricSnapshot struct {
	RoundAt  time.Time
	Fence    uint64
	Statuses map[string]struct {
		LastSuccessAt time.Time
		Complete      bool
		Resumability  string
	}
	Values struct {
		Tasks      *struct{ Counts map[string]float64 }
		Cache      *struct{ Objects, Bytes, Staging, Orphans, CleanupPending float64 }
		Intents    map[string]float64
		Protection *struct{ Counts, Blockers map[string]float64 }
	}
}

func (s metricSnapshot) specs() ([]metricSpec, error) {
	if s.Fence == 0 || s.RoundAt.IsZero() || time.Since(s.RoundAt) > 2*time.Minute || s.Values.Tasks == nil || s.Values.Cache == nil || s.Values.Intents == nil || s.Values.Protection == nil {
		return nil, fmt.Errorf("PostgreSQL metrics snapshot has not completed all four families")
	}
	for _, name := range []string{"tasks", "cache", "intents", "protection"} {
		if status := s.Statuses[name]; !status.Complete || status.Resumability != "aggregate_query" || status.LastSuccessAt.IsZero() {
			return nil, fmt.Errorf("PostgreSQL metrics snapshot has no successful aggregate status for %s", name)
		}
	}
	c := s.Values.Cache
	return []metricSpec{
		{"registry_hub_tasks", "state", s.Values.Tasks.Counts},
		{"registry_hub_blob_intents", "state", s.Values.Intents},
		{"registry_hub_solidification_protection_sessions", "state", s.Values.Protection.Counts},
		{"registry_hub_gc_blockers", "reason", s.Values.Protection.Blockers},
		{"registry_hub_cache_objects", "", map[string]float64{"": c.Objects}},
		{"registry_hub_cache_bytes", "", map[string]float64{"": c.Bytes}},
		{"registry_hub_cache_staging_objects", "", map[string]float64{"": c.Staging}},
		{"registry_hub_cache_orphan_objects", "", map[string]float64{"": c.Orphans}},
		{"registry_hub_cache_cleanup_pending_objects", "", map[string]float64{"": c.CleanupPending}},
	}, nil
}

func awaitGauges(ctx context.Context, pg postgres, auth testkit.BasicCredential, replicas []replica) (map[string]int, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	client := testkit.NewHTTPClient(6*time.Second, nil)
	counts := map[string]int{}
	err := retry(ctx, 2*time.Second, func() error {
		var snapshot metricSnapshot
		if err := pg.object(ctx, metricsKey, &snapshot); err != nil {
			return err
		}
		specs, err := snapshot.specs()
		if err != nil {
			return err
		}
		first, err := adminRead(ctx, client, &auth, replicas[0].adminURL+"/metrics")
		if err != nil {
			return err
		}
		second, err := adminRead(ctx, client, &auth, replicas[1].adminURL+"/metrics")
		if err != nil {
			return err
		}
		for _, spec := range specs {
			left, err := gaugeValues(first, spec)
			if err != nil {
				return fmt.Errorf("%s: %w", replicas[0].name, err)
			}
			right, err := gaugeValues(second, spec)
			if err != nil {
				return fmt.Errorf("%s: %w", replicas[1].name, err)
			}
			if !maps.Equal(left, right) {
				return fmt.Errorf("replicas disagree on %s: %v versus %v", spec.name, left, right)
			}
			counts[spec.name] = len(left)
		}
		return nil
	})
	return counts, err
}

func gaugeValues(metrics []byte, spec metricSpec) (map[string]float64, error) {
	samples, err := testkit.PrometheusSamples(metrics, spec.name)
	if err != nil {
		return nil, err
	}
	if len(samples) == 0 {
		return nil, fmt.Errorf("missing metric %s", spec.name)
	}
	actual := make(map[string]float64, len(samples))
	for _, sample := range samples {
		key, ok := sample.Labels[spec.label]
		if spec.label == "" && len(sample.Labels) != 0 || spec.label != "" && (!ok || key == "" || len(sample.Labels) != 1) {
			return nil, fmt.Errorf("unexpected labels for %s: %v", spec.name, sample.Labels)
		}
		if _, exists := actual[key]; exists {
			return nil, fmt.Errorf("duplicate %s series %q", spec.name, key)
		}
		if want := spec.expected[key]; sample.Value != want {
			return nil, fmt.Errorf("%s series %q is %v, PostgreSQL snapshot has %v", spec.name, key, sample.Value, want)
		}
		actual[key] = sample.Value
	}
	for key, want := range spec.expected {
		if _, exists := actual[key]; !exists && (want != 0 || spec.label == "") {
			return nil, fmt.Errorf("missing %s series %q from snapshot", spec.name, key)
		}
	}
	return actual, nil
}
