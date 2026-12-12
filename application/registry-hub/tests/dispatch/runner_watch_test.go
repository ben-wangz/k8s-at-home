package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
)

const watchRun = "test-run"
const watchScenario = "feature-large-layer"
const watchRevision = "242b9efb281e4768cbc3c992397c5cad57e9bc4f"

func TestAwaitRunnerPodReadsExitBeforePhaseCatchesUp(t *testing.T) {
	for _, exit := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("exit_%d", exit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opt := watchOptions(15 * time.Minute)
				finished := terminatedRunner(t, opt, exit)
				start := time.Now()
				result, err := awaitRunnerPod(t.Context(), opt, watchRun, watchScenario, watchRevision, "uid", 35*60, func(context.Context) (fields, error) {
					if time.Since(start) < 32*time.Minute {
						return watchPod("Running", "node", fields{"running": fields{}}), nil
					}
					return watchPod("Running", "node", finished), nil
				})
				if err != nil || result.ExitCode != exit || result.RunID != watchRun {
					t.Fatalf("handoff = %+v, err = %v, want exit %d", result, err, exit)
				}
			})
		})
	}
}

func TestAwaitRunnerPodAcceptsLateStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		opt := watchOptions(15 * time.Minute)
		finished := terminatedRunner(t, opt, 0)
		start := time.Now()
		result, err := awaitRunnerPod(t.Context(), opt, watchRun, watchScenario, watchRevision, "uid", 105, func(context.Context) (fields, error) {
			switch elapsed := time.Since(start); {
			case elapsed < 16*time.Minute:
				return watchPod("Pending", "", nil), nil
			case elapsed < 17*time.Minute:
				return watchPod("Pending", "node", fields{"waiting": fields{"reason": "ImagePullBackOff"}}), nil
			case elapsed < 18*time.Minute:
				return watchPod("Running", "node", fields{"running": fields{}}), nil
			default:
				return watchPod("Succeeded", "node", finished), nil
			}
		})
		if err != nil || result.ExitCode != 0 || result.RunID != watchRun || time.Since(start) != 18*time.Minute {
			t.Fatalf("late runner = %+v, err = %v after %s", result, err, time.Since(start))
		}
	})
}

func TestAwaitRunnerPodReportsLastObservationAtDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		pod        fields
	}{
		{"scheduling", "waiting for scheduling", watchPod("Pending", "", nil)},
		{"image pull", "image pull pending (ImagePullBackOff)", watchPod("Pending", "node", fields{"waiting": fields{"reason": "ImagePullBackOff"}})},
		{"started", "runner container started and running", watchPod("Running", "node", fields{"running": fields{}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opt := watchOptions(15 * time.Minute)
				start := time.Now()
				_, err := awaitRunnerPod(t.Context(), opt, watchRun, watchScenario, watchRevision, "uid", 105, func(context.Context) (fields, error) {
					return tc.pod, nil
				})
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("wait = %v, want deadline with %q", err, tc.want)
				}
				if elapsed := time.Since(start); elapsed != 15*time.Minute+725*time.Second {
					t.Fatalf("elapsed = %s, want unchanged overall budget", elapsed)
				}
			})
		})
	}
}

func TestReadPodResultRejectsInvalidHandoffAndPermanentPullFailure(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		pod        fields
	}{
		{"invalid handoff", "invalid or missing case-runner termination message", watchPod("Running", "node", fields{"terminated": fields{"exitCode": float64(0), "message": "invalid"}})},
		{"signaled", "terminated by signal 15", watchPod("Running", "node", fields{"terminated": fields{"signal": float64(15)}})},
		{"pod failed before start", "DeadlineExceeded", fields{"status": fields{"phase": "Failed", "reason": "DeadlineExceeded"}}},
		{"image unavailable", "image cannot be pulled", watchPod("Pending", "node", fields{"waiting": fields{"reason": "ErrImagePull", "message": "manifest unknown"}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, done, err := readPodResult(observeRunnerPod(tc.pod), watchOptions(time.Minute), watchRun, watchScenario, watchRevision)
			if !done || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("result done=%t, err=%v, want %q", done, err, tc.want)
			}
		})
	}
}

func TestAwaitRunnerPodStopsOnPermanentImagePullFailure(t *testing.T) {
	for _, tc := range []struct {
		name, reason, message string
	}{
		{"invalid reference", "InvalidImageName", "couldn't parse image name"},
		{"manifest missing", "ErrImagePull", "failed to resolve reference: manifest unknown"},
		{"unauthorized", "ErrImagePull", "failed to authorize: Unauthorized"},
		{"authentication required", "ImagePullBackOff", `Back-off pulling image "registry.local/case-runner": ErrImagePull: authentication required`},
		{"access denied", "ErrImagePull", "pull access denied, repository does not exist or may require authorization"},
		{"forbidden status", "ImagePullBackOff", "ErrImagePull: unexpected status from HEAD request to https://registry.local/v2/runner/manifests/latest: 403"},
		{"status prefix", "ErrImagePull", "registry response status: 403"},
		{"HTTP prefix", "ErrImagePull", "registry response HTTP: 401"},
		{"HTTP status code prefix", "ErrImagePull", "registry response HTTP status code: 404"},
		{"returned prefix", "ErrImagePull", "registry returned 401"},
		{"length beside permanent status", "ErrImagePull", "registry returned 403 (length: 429)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checks := 0
				_, err := awaitRunnerPod(t.Context(), watchOptions(15*time.Minute), watchRun, watchScenario, watchRevision, "uid", 105, func(context.Context) (fields, error) {
					checks++
					if checks > 1 {
						t.Fatal("permanent image pull error was polled again")
					}
					return watchPullFailure(tc.reason, tc.message), nil
				})
				if err == nil || !strings.Contains(err.Error(), "image cannot be pulled: "+tc.message) {
					t.Fatalf("wait = %v, want immediate image pull error", err)
				}
			})
		})
	}
}

func TestAwaitRunnerPodRetriesTransientOrUnknownImagePullFailure(t *testing.T) {
	for _, tc := range []struct {
		name, reason, message string
	}{
		{"proxy HTTP 500", "ErrImagePull", "pulling from host failed with status code [manifests sha256:abcd]: 500 Internal Server Error: upstream manifest not found"},
		{"token service HTTP 503", "ImagePullBackOff", "ErrImagePull: failed to authorize: unexpected status from token service: 503 Service Unavailable (unauthorized upstream)"},
		{"timeout", "ImagePullBackOff", "ErrImagePull: pull access denied on one mirror: other mirror: i/o timeout"},
		{"rate limit", "ErrImagePull", "unauthorized at first mirror: retry failed: HTTP 429 Too Many Requests"},
		{"EOF", "ErrImagePull", "proxy: manifest unknown; other host: unexpected EOF"},
		{"bare backoff", "ImagePullBackOff", `Back-off pulling image "registry.local/case-runner"`},
		{"error word in reference", "ErrImagePull", `failed to pull "registry.local/denied/case-runner": unclassified error`},
		{"content length", "ErrImagePull", "content-length: 404 bytes"},
		{"size field", "ImagePullBackOff", "size: 403"},
		{"proxy status with content length", "ErrImagePull", "proxy returned 502 (content-length: 404)"},
		{"transient and permanent statuses", "ErrImagePull", "proxy returned 502 (content-length: 404), upstream status: 403"},
		{"status word in reference", "ErrImagePull", `failed to pull "registry.local/status:404": unclassified error`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opt := watchOptions(15 * time.Minute)
				finished := terminatedRunner(t, opt, 0)
				start := time.Now()
				result, err := awaitRunnerPod(t.Context(), opt, watchRun, watchScenario, watchRevision, "uid", 105, func(context.Context) (fields, error) {
					if time.Since(start) < 4*time.Second {
						return watchPullFailure(tc.reason, tc.message), nil
					}
					return watchPod("Succeeded", "node", finished), nil
				})
				if err != nil || result.ExitCode != 0 || result.RunID != watchRun || time.Since(start) != 4*time.Second {
					t.Fatalf("wait = %+v, err = %v after %s, want successful retry", result, err, time.Since(start))
				}
			})
		})
	}
}

func watchPullFailure(reason, message string) fields {
	return watchPod("Pending", "node", fields{"waiting": fields{"reason": reason, "message": message}})
}

func watchOptions(pullTimeout time.Duration) options {
	return options{pullTimeout: pullTimeout, image: "registry.local/case-runner@sha256:" + strings.Repeat("a", 64)}
}

func watchPod(phase, node string, state fields) fields {
	status := fields{"phase": phase}
	if state != nil {
		status["containerStatuses"] = []any{fields{"name": handoff.Container, "state": state}}
	}
	return fields{"metadata": fields{"uid": "uid"}, "spec": fields{"nodeName": node}, "status": status}
}

func terminatedRunner(t *testing.T, opt options, exit int) fields {
	t.Helper()
	summary := handoff.CaseSummary{Name: watchScenario, Total: 1}
	switch exit {
	case 0:
		summary.Passed = 1
	case 1:
		summary.Failed = 1
	case 2:
		summary.BlockedEnvironment = 1
	}
	result := handoff.Result{RunID: watchRun, RepoCommit: watchRevision, RunnerImageDigest: handoff.ImageDigest(opt.image), ExitCode: exit,
		Cases: []handoff.CaseSummary{summary}, Evidence: handoff.Evidence{PodLabelSelector: handoff.RunLabel + "=" + watchRun, SceneRetained: true}}
	message, err := result.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return fields{"terminated": fields{"exitCode": float64(exit), "message": string(message)}}
}
