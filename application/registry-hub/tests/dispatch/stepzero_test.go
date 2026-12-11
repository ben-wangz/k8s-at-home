package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
)

const stepZeroBlocked = "blocked step-0 marker lookup"

func TestRunRoundStopsAtStepZeroDeadline(t *testing.T) {
	pidFile := installBlockedStepZero(t)
	args := stepZeroRunArgs(t.TempDir())
	opt, err := parseOptions(args[0], args[1:])
	if err != nil {
		t.Fatal(err)
	}
	// The outer deadline is a failsafe; only the shorter step-0 budget should fire.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started := time.Now()
	code, err := runRound(ctx, opt, time.Second)
	if code != 2 || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), stepZeroBlocked) || ctx.Err() != nil {
		t.Fatalf("run = (%d, %v), outer context = %v; want exit 2 at the step-0 deadline", code, err, ctx.Err())
	}
	pid, err := readKubectlPID(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	assertKubectlStopped(t, pid)
	t.Logf("step-0 deadline: exit %d after %v, kubectl PID %d gone", code, time.Since(started), pid)
}

func TestDispatchStopsAtStepZeroOnSignal(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "dispatch")
	buildCtx, cancelBuild := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancelBuild()
	if output, err := exec.CommandContext(buildCtx, "go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build dispatch: %v\n%s", err, output)
	}
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			pidFile := installBlockedStepZero(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, binary, stepZeroRunArgs(t.TempDir())...)
			cmd.WaitDelay = 2 * time.Second
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			pid, signalErr := waitForKubectlPID(ctx, pidFile)
			started := time.Now()
			if signalErr == nil {
				signalErr = cmd.Process.Signal(sig)
			}
			if signalErr != nil {
				cancel()
			}
			err := cmd.Wait()
			if signalErr != nil {
				t.Fatalf("signal dispatch after step-0 lookup starts: %v\n%s", signalErr, &output)
			}
			if cmd.ProcessState.ExitCode() != 2 || ctx.Err() != nil || !strings.Contains(output.String(), "context canceled") || !strings.Contains(output.String(), stepZeroBlocked) {
				t.Fatalf("dispatch after %v = %v (context: %v), want exit 2 during step-0 lookup\n%s", sig, err, ctx.Err(), &output)
			}
			assertKubectlStopped(t, pid)
			t.Logf("%v: exit %d after %v, kubectl PID %d gone", sig, cmd.ProcessState.ExitCode(), time.Since(started), pid)
		})
	}
}

func stepZeroRunArgs(root string) []string {
	return []string{"run", "--id", shutdownRoundID, "--scenario", handoff.SmokeScenario,
		"--repo-root", root, "--repo-commit", strings.Repeat("a", 40),
		"--runner-image", "example.test/runner@sha256:" + strings.Repeat("b", 64)}
}

func installBlockedStepZero(t *testing.T) string {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "kubectl.pid")
	t.Setenv("FAKE_STEP_ZERO_PID", pidFile)
	// exec keeps the blocking process at kubectl's PID. Descendants require external supervision.
	installShutdownKubectl(t, fmt.Sprintf(`case "$3:$4:$5" in
    create:-f:-|replace:-f:-) exec cat ;;
    get:configmap:%s) %s ;;
    get:configmaps:-l)
        [ "$6" = %s ]
        printf '%%s\n' %q >&2
        printf '%%s\n' "$$" > "$FAKE_STEP_ZERO_PID"
        exec sleep 30 ;;
    *) exit 99 ;;
esac
`, roundName(shutdownRoundID), printActiveMarker(), handoff.RoleLabel+"="+roundRole, stepZeroBlocked))
	t.Cleanup(func() {
		if t.Failed() {
			if pid, err := readKubectlPID(pidFile); err == nil {
				if process, err := os.FindProcess(pid); err == nil {
					_ = process.Kill()
					_ = process.Release()
				}
			}
		}
	})
	return pidFile
}

func readKubectlPID(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	if len(data) == 0 {
		return 0, os.ErrNotExist // The fake kubectl has opened the file but not written its PID yet.
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("invalid kubectl PID %q", data)
	}
	return pid, nil
}

func waitForKubectlPID(ctx context.Context, path string) (int, error) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if pid, err := readKubectlPID(path); !errors.Is(err, os.ErrNotExist) {
			return pid, err
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
		}
	}
}

func assertKubectlStopped(t *testing.T, pid int) {
	t.Helper()
	process, err := os.FindProcess(pid)
	if err == nil {
		defer process.Release()
		err = process.Signal(syscall.Signal(0))
	}
	if !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("kubectl PID %d still present or could not be checked: %v", pid, err)
	}
}
