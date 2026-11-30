package diagnostics

import (
	"fmt"
	"slices"
)

func verifySummaryCoverage(snapshot report) error {
	state := snapshot.Domains["state"]
	for _, category := range []string{"storage_inventory_output", "diagnostic_events", "terminal_work_history", "terminal_transfer_history"} {
		if !slices.Contains(state.SummaryOnlyCategories, category) {
			return fmt.Errorf("storage report does not declare summary coverage for %s", category)
		}
	}
	if snapshot.Cost.InputObjects < 1 || snapshot.Cost.OutputObjects < 1 || snapshot.Cost.OutputBytes < 1 {
		return fmt.Errorf("storage report lacks collection cost evidence")
	}
	var summaryObjects int64
	seen := make(map[string]bool, len(state.SummaryOnlyCategories))
	for _, category := range state.SummaryOnlyCategories {
		if seen[category] {
			return fmt.Errorf("storage report repeats summary coverage for %s", category)
		}
		seen[category] = true
		summaryObjects += state.Categories[category].Objects
	}
	if summaryObjects != snapshot.Cost.SummaryOnlyObjects {
		return fmt.Errorf("summary-only object cost differs from category accounting")
	}
	return nil
}
