package main

import (
	"testing"

	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func TestQuiesceOnlyPassingNonFinalScenario(t *testing.T) {
	for _, c := range []struct {
		code       int
		scenario   string
		next, want bool
	}{
		{0, "feature-gc", true, true}, {0, "feature-gc", false, false}, {1, "feature-gc", true, false},
		{2, "feature-gc", true, false}, {0, handoff.SmokeScenario, true, false},
	} {
		if got := shouldQuiesce(handoff.Result{ExitCode: c.code}, c.scenario, c.next); got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
	}
}

func TestQuiesceHelperFilterKeepsTerminalEvidence(t *testing.T) {
	pod := testkit.Object{Kind: "Pod", Name: "helper", Labels: map[string]string{testIDLabel: "run", fixtureManagerLabel: fixtureManager}}
	for _, c := range []struct {
		phase, id, name string
		want            bool
	}{
		{"Running", "run", "helper", true}, {"Pending", "run", "helper", true}, {"Failed", "run", "helper", false},
		{"Succeeded", "run", "helper", false}, {"Running", "other", "helper", false}, {"Running", "run", podName("run"), false},
	} {
		pod.Name = c.name
		pod.Raw = fields{"status": fields{"phase": c.phase}}
		if got := shouldDeleteHelper(pod, c.id); got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
	}
}
