package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases"
	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/runner"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
	"github.com/ben-wangz/registry-hub-tests/internal/testpod"
)

const terminationLog = "/dev/termination-log"

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if len(args) > 0 && args[0] == "case" {
		if err := child(ctx, args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	started := time.Now().UTC()
	report := testkit.RunRecord{
		ID: os.Getenv("CASE_RUNNER_RUN_ID"), ScenarioID: os.Getenv("CASE_RUNNER_SCENARIO"),
		Namespace: handoff.Namespace, KubeContext: handoff.Context, GitRevision: os.Getenv("CASE_RUNNER_BUILD_COMMIT"),
		RunnerImageDigest: os.Getenv("CASE_RUNNER_IMAGE_DIGEST"), ImageReference: os.Getenv("CASE_RUNNER_SUT_IMAGE"),
		StartedAt: started, Cases: map[string]testkit.CaseResult{},
	}
	err := execute(ctx, args, &report)
	code := 0
	report.State = "passed"
	if err != nil {
		code, report.State = 2, "blocked-environment"
		for _, result := range report.Cases {
			if result.Status == "failed" || result.Status == "timeout" {
				code, report.State = 1, "failed"
				break
			}
		}
		if ctx.Err() != nil {
			code, report.State = 2, "blocked-environment"
		}
		report.Failure = err.Error()
		fmt.Fprintln(os.Stderr, err)
	}
	finished := time.Now().UTC()
	report.FinishedAt = &finished
	if err := writeResult(report, started, code); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	return code
}

func writeResult(report testkit.RunRecord, started time.Time, code int) error {
	fmt.Println("run.json")
	if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
		return err
	}
	data, err := handoff.Summarize(report, started, code).Encode()
	if err != nil {
		return err
	}
	return os.WriteFile(terminationLog, data, 0600)
}

func execute(ctx context.Context, selected []string, report *testkit.RunRecord) error {
	if err := testkit.ValidateRunID(report.ID); err != nil {
		return err
	}
	if !handoff.CommitOK(report.GitRevision) || report.GitRevision != os.Getenv("CASE_RUNNER_EXPECTED_COMMIT") ||
		handoff.ImageDigest("runner@"+report.RunnerImageDigest) == "" {
		return fmt.Errorf("environment: runner build identity does not match the dispatch request")
	}
	if err := inCluster(); err != nil {
		return err
	}
	if report.ScenarioID == handoff.SmokeScenario {
		return smoke(ctx, report)
	}
	registered, err := cases.Registry()
	if err != nil {
		return err
	}
	runtime, err := runner.New(os.Getenv("REGISTRY_HUB_TEST_REPO_ROOT"), registered)
	if err != nil {
		return err
	}
	return runtime.ExecutePrepared(ctx, report, selected, "/run/fixture", os.Getenv("CASE_RUNNER_UPSTREAM_FIXTURE"), os.Getenv("CASE_RUNNER_STATE_FIXTURE"))
}

func inCluster() error {
	if _, err := testpod.CallbackIP(); err != nil {
		return err
	}
	const account = "/var/run/secrets/kubernetes.io/serviceaccount/"
	namespace, err := os.ReadFile(account + "namespace")
	if err != nil || strings.TrimSpace(string(namespace)) != handoff.Namespace {
		return fmt.Errorf("environment: case-runner requires its develop service account")
	}
	if _, err := os.Stat(account + "token"); err != nil {
		return err
	}
	workDir, err := os.MkdirTemp("", "rh-case-runner-")
	if err != nil {
		return err
	}
	config := filepath.Join(workDir, "kubeconfig")
	if err := os.WriteFile(config, []byte(`apiVersion: v1
kind: Config
clusters:
- name: kubernetes
  cluster:
    server: https://kubernetes.default.svc:443
    certificate-authority: /var/run/secrets/kubernetes.io/serviceaccount/ca.crt
users:
- name: case-runner
  user:
    tokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
contexts:
- name: case-runner
  context:
    cluster: kubernetes
    user: case-runner
    namespace: develop
current-context: case-runner
`), 0600); err != nil {
		return err
	}
	for key, value := range map[string]string{"KUBECONFIG": config, "XDG_STATE_HOME": workDir, "HELM_CACHE_HOME": filepath.Join(workDir, "helm"), "HELM_CONFIG_HOME": filepath.Join(workDir, "helm"), "HELM_DATA_HOME": filepath.Join(workDir, "helm")} {
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	return nil
}

func child(ctx context.Context, args []string) error {
	if os.Getenv("KUBECONFIG") == "" {
		return fmt.Errorf("case child requires case-runner context")
	}
	if _, err := testpod.CallbackIP(); err != nil {
		return err
	}
	flags := flag.NewFlagSet("case", flag.ContinueOnError)
	id := flags.String("id", "", "case ID")
	path := flags.String("context-file", "", "run context file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	registered, err := cases.Registry()
	if err != nil {
		return err
	}
	index, err := testkit.ValidateCases(registered)
	if err != nil {
		return err
	}
	return runner.ExecuteCase(ctx, index, *id, *path)
}
