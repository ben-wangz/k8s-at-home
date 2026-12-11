package gc

import (
	"strings"
	"testing"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func TestGCStartupMonitorUsesContinuousOwnedBlock(t *testing.T) {
	type fields = map[string]any
	pod := testkit.Object{Name: "gc-pod", UID: "pod-uid", Raw: fields{
		"metadata": fields{"ownerReferences": []any{fields{"kind": "Job", "name": "gc", "uid": "job-uid"}}},
		"status":   fields{"phase": "Pending", "conditions": []any{fields{"type": "PodScheduled", "status": "False", "reason": "Unschedulable", "message": "Insufficient memory"}}},
	}}
	now := time.Unix(1000, 0)
	monitor := gcStartupMonitor{job: "gc", uid: "job-uid"}
	for _, step := range []struct {
		after              time.Duration
		present, wantError bool
	}{
		{0, true, false}, {89 * time.Second, true, false}, {90 * time.Second, false, false},
		{91 * time.Second, true, false}, {180 * time.Second, true, false}, {181 * time.Second, true, true},
	} {
		var pods []testkit.Object
		if step.present {
			pods = append(pods, pod)
		}
		err := monitor.observe(now.Add(step.after), pods)
		if !step.wantError && err != nil || step.wantError && (err == nil || !strings.HasPrefix(err.Error(), "environment:") || !strings.Contains(err.Error(), "Insufficient memory")) {
			t.Fatalf("%+v: %v", step, err)
		}
	}
	other := gcStartupMonitor{job: "gc", uid: "other"}
	if err := other.observe(now, []testkit.Object{pod}); err != nil || len(other.blocked) != 0 {
		t.Fatalf("observed unrelated pod: %v", err)
	}
}
