package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func TestCasePlanContinuesAfterEnvironmentalBlock(t *testing.T) {
	bin := t.TempDir()
	kubectl := `#!/bin/sh
printf '%s\n' '{"spec":{"clusterIP":"127.0.0.1","ports":[{"name":"registry","port":5000},{"name":"admin","port":8080}]}}'
`
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(kubectl), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct {
		name, hardStatus string
		hardErr          error
	}{
		{name: "environment only"},
		{name: "assertion fail fast", hardStatus: "failed", hardErr: errors.New("assertion: expected a ready fixture")},
		{name: "deadline fail fast", hardStatus: "timeout", hardErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			order := []string{"callback", "requires-callback", "transitive", "ordered-only", "assertion", "later"}
			cases := make(map[string]testkit.Case)
			report := testkit.RunRecord{Attempt: 1, Cases: make(map[string]testkit.CaseResult)}
			for _, id := range order {
				def := testkit.Definition{ID: id}
				switch id {
				case "requires-callback":
					def.DependsOn = []string{"callback"}
				case "transitive":
					def.DependsOn = []string{"requires-callback"}
				case "ordered-only":
					def.RunAfter = []string{"callback"}
				}
				cases[id] = testkit.Case{Definition: def}
				report.Cases[id] = testkit.CaseResult{Status: "not-run"}
			}
			var executed []string
			const callbackError = "initializer scenario startup: environment: callback refused"
			run := func(ctx context.Context, item testkit.Case, env testkit.CaseContext, _, _ string) error {
				id := item.Definition.ID
				executed = append(executed, id)
				output := testkit.CaseResultFile{CaseID: id, Status: "passed"}
				var caseErr error
				switch id {
				case "callback":
					caseErr = fmt.Errorf("initializer scenario startup: %w", errors.New("environment: callback refused"))
				case "assertion":
					caseErr = tc.hardErr
				}
				if caseErr != nil {
					output.Status, output.Error = childFailureStatus(ctx, caseErr), caseErr.Error()
				}
				if err := testkit.WriteJSONAtomic(filepath.Join(env.OutputDir, "result.json"), output); err != nil {
					t.Fatal(err)
				}
				return caseErr
			}
			runtime := Runtime{}
			failed, err := runtime.executeCases(t.Context(), nil, stateDir, filepath.Join(stateDir, "context.json"), testkit.CaseContext{}, cases, Plan{Order: order}, &report, run)
			if err == nil || !strings.Contains(err.Error(), callbackError) {
				t.Fatalf("run must fail acceptance with callback evidence, got %v", err)
			}
			wantExecuted := []string{"callback", "ordered-only", "assertion", "later"}
			assertionStatus, laterStatus := "passed", "passed"
			if tc.hardErr != nil {
				wantExecuted = wantExecuted[:3]
				assertionStatus, laterStatus = tc.hardStatus, "not-run"
				if failed != "assertion" || !errors.Is(err, tc.hardErr) {
					t.Fatalf("expected assertion to stop the run, got %q, %v", failed, err)
				}
			} else if failed != "" {
				t.Fatalf("environmental block stopped the plan at %q", failed)
			}
			if !slices.Equal(executed, wantExecuted) {
				t.Fatalf("executed = %v, want %v", executed, wantExecuted)
			}
			stored, err := readRecord(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{caseBlockedEnvironment, "blocked", "blocked", "passed", assertionStatus, laterStatus}
			for i, id := range order {
				if got := stored.Cases[id].Status; got != want[i] {
					t.Errorf("%s status = %s, want %s", id, got, want[i])
				}
			}
			var output testkit.CaseResultFile
			if err := testkit.ReadJSON(stored.Cases["callback"].OutputFile, &output); err != nil || output.Status != caseBlockedEnvironment || output.Error != callbackError || stored.Cases["callback"].Error != callbackError {
				t.Fatalf("callback evidence = %+v, read error = %v", output, err)
			}
		})
	}
}

func TestCaseFailureStatusDoesNotMaskAssertionOrCancellation(t *testing.T) {
	if got := childFailureStatus(t.Context(), errors.New("assertion failed: saw environment: in response")); got != "failed" {
		t.Fatalf("assertion status = %s", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := childFailureStatus(ctx, errors.New("environment: callback refused")); got != "failed" {
		t.Fatalf("canceled case status = %s", got)
	}
}
