package main

import (
	"reflect"
	"testing"

	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func TestPodObjectRunnerScheduling(t *testing.T) {
	const release = "rh-gc-test-run"
	wantResources := fields{
		"requests": fields{"cpu": "100m", "memory": "128Mi"},
		"limits":   fields{"cpu": "1", "memory": "1Gi"},
	}
	wantGCAffinity := fields{
		"podAntiAffinity": fields{
			"preferredDuringSchedulingIgnoredDuringExecution": []fields{{
				"weight": 100,
				"podAffinityTerm": fields{
					"topologyKey": "kubernetes.io/hostname",
					"labelSelector": fields{"matchLabels": map[string]string{
						"app.kubernetes.io/instance":  "rh-gc-test-run",
						"app.kubernetes.io/component": "registry",
					}},
				},
			}},
		},
	}
	for _, tc := range []struct {
		name, scenario, release string
		wantAffinity            fields
	}{
		{name: "feature-gc", scenario: "feature-gc", release: release, wantAffinity: wantGCAffinity},
		{name: "runner-smoke", scenario: handoff.SmokeScenario, release: release},
		{name: "no release", scenario: "feature-gc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := podObject(options{id: "test-run"}, "test-run", tc.scenario, tc.release, "revision", "", 105)
			spec := testkit.Map(pod["spec"])
			containers, ok := spec["containers"].([]fields)
			if !ok || len(containers) != 1 || containers[0]["name"] != handoff.Container {
				t.Fatalf("expected one %s container, got %v", handoff.Container, spec["containers"])
			}
			if got := containers[0]["resources"]; !reflect.DeepEqual(got, wantResources) {
				t.Errorf("resources = %v, want %v", got, wantResources)
			}
			got, exists := spec["affinity"]
			if tc.wantAffinity == nil {
				if exists {
					t.Errorf("unexpected affinity: %v", got)
				}
			} else if !reflect.DeepEqual(got, tc.wantAffinity) {
				t.Errorf("affinity = %v, want %v", got, tc.wantAffinity)
			}
		})
	}
}
