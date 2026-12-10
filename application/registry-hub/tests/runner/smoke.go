package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/apimock"
	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
	"github.com/ben-wangz/registry-hub-tests/internal/testpod"
)

func smoke(ctx context.Context, report *testkit.RunRecord) error {
	ctx, cancel := context.WithTimeout(ctx, 105*time.Second)
	defer cancel()
	started := time.Now().UTC()
	const name = "mock-api-callback"
	report.Plan = []string{name}
	status := "blocked-environment"
	err := smokeCallback(ctx, report.ID)
	if err == nil {
		status = "passed"
		if os.Getenv("CASE_RUNNER_SMOKE_FAIL") == "true" {
			status, err = "failed", fmt.Errorf("injected smoke assertion failure")
		}
	}
	result := testkit.CaseResult{Status: status, StartedAt: started, FinishedAt: time.Now().UTC(), Duration: time.Since(started)}
	if err != nil {
		result.Error = err.Error()
	}
	report.Cases[name] = result
	return err
}

func smokeCallback(ctx context.Context, id string) error {
	version, err := testkit.Command(ctx, "helm", "version", "--template={{.Version}}")
	if err != nil {
		return err
	}
	if actual := strings.TrimSpace(string(version.Stdout)); actual != "v3.17.3" {
		return fmt.Errorf("environment: unexpected Helm version %q", actual)
	}
	fmt.Println("Helm v3.17.3")
	version, err = testkit.Command(ctx, "oras", "version")
	if err != nil {
		return fmt.Errorf("environment: verify ORAS version: %w", err)
	}
	line, _, _ := strings.Cut(string(version.Stdout), "\n")
	actual, _ := strings.CutPrefix(line, "Version:")
	base, _, _ := strings.Cut(strings.TrimSpace(actual), "+")
	if base != "1.2.3" {
		return fmt.Errorf("environment: unexpected ORAS version line %q", line)
	}
	fmt.Println("ORAS v" + strings.TrimSpace(actual))
	ip, err := testpod.CallbackIP()
	if err != nil {
		return err
	}
	api, err := apimock.New(ip, "")
	if err != nil {
		return err
	}
	defer api.Close()
	directory, err := os.MkdirTemp("", "rh-smoke-")
	if err != nil {
		return err
	}
	release := "rh-smoke-" + id
	cluster := testpod.Cluster{Env: testkit.CaseContext{RunID: id, Release: release, Fullname: release + "-registry-hub", Namespace: handoff.Namespace, KubeContext: handoff.Context, OutputDir: directory}}
	target := "https://" + net.JoinHostPort(ip.String(), strconv.Itoa(api.Port)) + "/healthz"
	exit, err := cluster.Run(ctx, release+"-probe", testpod.BusyboxImage, map[string]any{
		"containers": []map[string]any{{"name": "probe", "image": testpod.BusyboxImage,
			"command": []string{"wget", "-T", "5", "-O", "-", "--no-check-certificate", target}}},
	})
	if err != nil {
		return fmt.Errorf("environment: smoke callback: %w", err)
	}
	if exit.Code != 0 {
		return fmt.Errorf("environment: smoke callback exit %d: %s", exit.Code, exit.Logs)
	}
	fmt.Println("Mock API health check passed from", release+"-probe")
	return nil
}
