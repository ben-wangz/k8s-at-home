package idlewritebudget

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAdminRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
		err    string
	}{
		{"success", http.StatusOK, `{"ready":true}`, `{"ready":true}`, ""},
		{"forbidden", http.StatusForbidden, `{"error":"forbidden"}`, "", "unexpected HTTP status 403 Forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()

			body, err := adminRead(t.Context(), server.Client(), nil, server.URL)
			if tc.err != "" {
				if err == nil || err.Error() != tc.err || body != nil {
					t.Fatalf("adminRead() = %q, %v; want nil, %q", body, err, tc.err)
				}
				return
			}
			if err != nil || string(body) != tc.want {
				t.Fatalf("adminRead() = %q, %v; want %q, nil", body, err, tc.want)
			}
		})
	}
}

func TestIdleWindowBudgetAndRetryBand(t *testing.T) {
	valid := window{Seconds: 600, StatementsPerSecond: 5, RowsPerSecond: 5, MergedCheckpoints: 20}
	valid.Before.CleanupPending, valid.Middle.CleanupPending, valid.After.CleanupPending = 9, 9, 9
	cases := []struct {
		name          string
		change        func(*window)
		valid, budget bool
	}{
		{"boundary", func(*window) {}, true, false},
		{"short", func(w *window) { w.Seconds = 599.99 }, false, false},
		{"above DML limit", func(w *window) { w.StatementsPerSecond = 5.01 }, false, true},
		{"changed rows recorded separately", func(w *window) { w.RowsPerSecond = 6 }, true, false},
		{"extra checkpoint", func(w *window) { w.MergedCheckpoints++ }, false, false},
		{"legacy write", func(w *window) { w.LegacyCheckpoints++ }, false, false},
		{"queue ran", func(w *window) { w.End.Starts++; w.End.Finishes++ }, false, false},
		{"scheduler backlog grew", func(w *window) { w.Middle.SchedulerCleanupPending = 2; w.After.SchedulerCleanupPending = 3 }, false, false},
		{"diagnostics dropped", func(w *window) { w.FinalDrops.DroppedBatches++ }, false, false},
		{"reset", func(w *window) { w.End.StatementsReset = "reset" }, false, false},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			w := valid
			item.change(&w)
			err := w.validate()
			var over budgetError
			if (err == nil) != item.valid || errors.As(err, &over) != item.budget {
				t.Fatalf("validate() = %v", err)
			}
		})
	}
}

func TestIdleRetryIsLimitedToFirstWindowAndSevenStatements(t *testing.T) {
	if !retryIdleWindow(1, budgetError{7}) || retryIdleWindow(1, budgetError{7.01}) || retryIdleWindow(2, budgetError{6}) || retryIdleWindow(1, errors.New("checkpoint limit")) {
		t.Fatal("retry must be limited to the first window and the DML retry band")
	}
}

func TestXminAttributionKeepsDistinctWorkerPrefixes(t *testing.T) {
	before := map[string]string{"background/v1/source-checkpoints/a": "1", "inventory/v1/deleted": "1", "leases/background/queue/inventory": "2", "background/v1/maintenance-checkpoints/unchanged": "3"}
	after := map[string]string{"background/v1/source-checkpoints/a": "2", "inventory/v1/added": "4", "leases/background/queue/inventory": "2", "background/v1/maintenance-checkpoints/unchanged": "3"}
	got := attribute(before, after, 2)
	if len(got) != 2 || got["background/v1/source-checkpoints"] != (prefixDelta{Updated: 1, ChangedKeysPerSecond: .5}) || got["inventory/v1"] != (prefixDelta{Inserted: 1, Deleted: 1, ChangedKeysPerSecond: 1}) {
		t.Fatalf("attribution = %#v", got)
	}
}

func TestGaugeMustMatchPostgresSnapshot(t *testing.T) {
	spec := metricSpec{"rhub_count", "state", map[string]float64{"done": 2}}
	if measured, err := gaugeValues([]byte("rhub_count{state=\"done\"} 2\nrhub_count{state=\"pending\"} 0\n"), spec); err != nil || len(measured) != 2 {
		t.Fatalf("gaugeValues = %v, %v", measured, err)
	}
	for _, fixture := range []string{"", "rhub_count{state=\"pending\"} 0", "rhub_count{state=\"done\"} 1", "rhub_count{state=\"done\",kind=\"task\"} 2"} {
		if _, err := gaugeValues([]byte(fixture), spec); err == nil {
			t.Fatalf("accepted mismatching gauge %q", fixture)
		}
	}
}

func TestSyntheticEventBatchIdentity(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 30, 0, 0, time.UTC)
	one, err := failureBatch("sample", now)
	if err != nil {
		t.Fatal(err)
	}
	two, err := failureBatch("sample", now)
	if err != nil || one.ID != two.ID || one.Date != "20261207" || one.Events[0].Result != "failed" || len(one.ContentSHA256) != 64 {
		t.Fatalf("batch = %+v, %v", one, err)
	}
	raw, err := json.Marshal(one)
	if err != nil || !json.Valid(raw) {
		t.Fatalf("invalid batch %q: %v", raw, err)
	}
}
