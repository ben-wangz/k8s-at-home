package diagnostics

import (
	"strings"
	"testing"
)

func TestVerifySummaryCoverageReconcilesAllSummaryCategories(t *testing.T) {
	snapshot := report{Domains: map[string]domain{
		"state": {
			SummaryOnlyCategories: []string{"storage_inventory_output", "diagnostic_events", "terminal_work_history", "terminal_transfer_history"},
			Categories: map[string]usage{
				"storage_inventory_output":  {Objects: 2},
				"diagnostic_events":         {Objects: 3},
				"terminal_work_history":     {Objects: 4},
				"terminal_transfer_history": {Objects: 5},
			},
		},
	}}
	snapshot.Cost.InputObjects, snapshot.Cost.OutputObjects, snapshot.Cost.OutputBytes = 1, 1, 1
	snapshot.Cost.SummaryOnlyObjects = 14
	if err := verifySummaryCoverage(snapshot); err != nil {
		t.Fatalf("valid summary rejected: %v", err)
	}
	snapshot.Cost.SummaryOnlyObjects = 2
	if err := verifySummaryCoverage(snapshot); err == nil || !strings.Contains(err.Error(), "object cost") {
		t.Fatalf("incorrect total accepted: %v", err)
	}
	snapshot.Cost.SummaryOnlyObjects = 14
	state := snapshot.Domains["state"]
	state.SummaryOnlyCategories = state.SummaryOnlyCategories[:3]
	snapshot.Domains["state"] = state
	if err := verifySummaryCoverage(snapshot); err == nil || !strings.Contains(err.Error(), "terminal_transfer_history") {
		t.Fatalf("missing coverage accepted: %v", err)
	}
}
