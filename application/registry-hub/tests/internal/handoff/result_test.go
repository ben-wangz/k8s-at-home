package handoff

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func TestTruncationKeepsIdentityAndTotals(t *testing.T) {
	report := testkit.RunRecord{ID: "run-1", ScenarioID: "feature-minimal", GitRevision: strings.Repeat("a", 40), RunnerImageDigest: "sha256:" + strings.Repeat("b", 64), Cases: map[string]testkit.CaseResult{}}
	for i := range 100 {
		name := fmt.Sprintf("case-%02d-%s", i, strings.Repeat("x", 90))
		report.Plan = append(report.Plan, name)
		report.Cases[name] = testkit.CaseResult{Status: "passed"}
	}
	data, err := Summarize(report, time.Now(), 0).Encode()
	if err != nil || len(data) > TerminationLimit {
		t.Fatalf("termination bytes %d: %v", len(data), err)
	}
	got, err := Decode(string(data), report.ID, report.ScenarioID, report.GitRevision, report.RunnerImageDigest, 0)
	if err != nil || got.Cases[0].Passed != 100 || got.OmittedCaseDetails == 0 {
		t.Fatalf("result = %+v, error = %v", got, err)
	}
	if _, err := Decode(string(data), report.ID, report.ScenarioID, report.GitRevision, report.RunnerImageDigest, 1); err == nil {
		t.Fatal("accepted mismatched exit code")
	}
}
