package main

import (
	"context"
	"strings"
	"testing"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func TestEntrypointRequiresDownwardAPIAndBuildIdentity(t *testing.T) {
	commit := strings.Repeat("a", 40)
	report := testkit.RunRecord{ID: "smoke-test", GitRevision: commit, RunnerImageDigest: "sha256:" + strings.Repeat("b", 64)}
	t.Setenv("CASE_RUNNER_EXPECTED_COMMIT", "")
	if err := execute(context.Background(), nil, &report); err == nil || !strings.Contains(err.Error(), "build identity") {
		t.Fatalf("unexpected mismatch result: %v", err)
	}
	t.Setenv("CASE_RUNNER_EXPECTED_COMMIT", commit)
	t.Setenv("CASE_RUNNER_POD_IP", "")
	if err := execute(context.Background(), nil, &report); err == nil || !strings.Contains(err.Error(), "CASE_RUNNER_POD_IP") {
		t.Fatalf("unexpected local result: %v", err)
	}
}
