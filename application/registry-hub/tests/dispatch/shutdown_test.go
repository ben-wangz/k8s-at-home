package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
)

const shutdownRoundID = "shutdown-test"

func TestCleanupCommandStopsAtDeadline(t *testing.T) {
	for _, phase := range []string{"marker lookup", "fallback list"} {
		t.Run(phase, func(t *testing.T) {
			message := "blocked " + phase
			script := fmt.Sprintf("printf '%%s\\n' %q >&2\nexec sleep 60\n", message)
			if phase == "fallback list" {
				script = `if [ "$5" = rh-dispatch-round-shutdown-test ]; then
    printf '%s\n' 'Error from server (NotFound)' >&2
    exit 1
fi
` + script
			}
			installShutdownKubectl(t, script)
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			if code, err := command(ctx, []string{"cleanup", "--run", shutdownRoundID}); code != 2 || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), message) {
				t.Fatalf("cleanup = (%d, %v), want exit 2 with deadline exceeded during %s", code, err, phase)
			}
		})
	}
}

func TestFinalizeRunStopsWhenCleanupIsCanceled(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "cleanup-started")
	t.Setenv("FAKE_CLEANUP_READY", ready)
	installShutdownKubectl(t, `case "$3" in
    replace) cat; : > "$FAKE_CLEANUP_READY.finished" ;;
    get)
        if [ -f "$FAKE_CLEANUP_READY.finished" ]; then
            : > "$FAKE_CLEANUP_READY"
            exec sleep 60
        fi
        `+printActiveMarker()+` ;;
    *) exit 99 ;;
esac
`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- finalizeRun(ctx, shutdownRoundID, true) }()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	limit := time.NewTimer(5 * time.Second)
	defer limit.Stop()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case err := <-finished:
			t.Fatalf("finalize returned before cleanup: %v", err)
		case <-limit.C:
			t.Fatal("fake kubectl never reached cleanup")
		case <-ticker.C:
		}
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("finalize = %v, want canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finalize did not stop after cancellation")
	}
}

func TestFinishRoundBoundsMarkerWriteAfterCancellation(t *testing.T) {
	installShutdownKubectl(t, `case "$3" in
    get) `+printActiveMarker()+` ;;
    replace) printf '%s\n' 'blocked marker write' >&2; exec sleep 60 ;;
    *) exit 99 ;;
esac
`)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	finished := make(chan error, 1)
	go func() { finished <- finishRound(ctx, shutdownRoundID) }()
	select {
	case err := <-finished:
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "blocked marker write") {
			t.Fatalf("finish round = %v, want deadline exceeded during marker write", err)
		}
	case <-time.After(12 * time.Second):
		t.Fatal("finish round did not honor its deadline")
	}
}

func installShutdownKubectl(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte("#!/bin/sh\nset -eu\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func printActiveMarker() string {
	return fmt.Sprintf(`printf '%%s\n' '{"metadata":{"name":%q,"labels":{%q:%q,%q:%q}},"data":{"state":"active"}}'`,
		roundName(shutdownRoundID), handoff.RoundLabel, shutdownRoundID, handoff.RoleLabel, roundRole)
}
