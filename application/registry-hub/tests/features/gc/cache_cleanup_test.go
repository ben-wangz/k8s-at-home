package gc

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCacheCleanupRequiresLiveEvidenceForTheTargetBlob(t *testing.T) {
	for _, test := range []struct {
		name, consistency, digest, role, state string
		readErrors                             map[string]any
		missing, wantError                     bool
	}{
		{name: "automatic cleanup already removed target", consistency: "live", digest: "target", role: "blob", state: "missing", missing: true},
		{name: "cache remains", consistency: "live", digest: "target", role: "blob", state: "complete"},
		{name: "unknown is not a miss", consistency: "live", digest: "target", role: "blob", state: "unknown"},
		{name: "snapshot cannot prove current state", consistency: "snapshot", digest: "target", role: "blob", state: "missing", wantError: true},
		{name: "other blob is not evidence", consistency: "live", digest: "other", role: "blob", state: "missing", wantError: true},
		{name: "manifest is not target blob", consistency: "live", digest: "target", role: "manifest", state: "missing", wantError: true},
		{name: "read failure cannot prove a miss", consistency: "live", digest: "target", role: "blob", state: "missing", readErrors: map[string]any{"cache": "unavailable"}, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			page := map[string]any{"consistency": test.consistency, "items": []any{map[string]any{
				"digest": test.digest, "role": test.role, "cacheState": test.state, "readErrors": test.readErrors,
			}}}
			state, err := cacheDependencyState(page, "target")
			if (err == nil && state == "missing") != test.missing || (err != nil) != test.wantError || (err == nil && state != test.state) {
				t.Fatalf("state=%q err=%v; want state=%q missing=%v error=%v", state, err, test.state, test.missing, test.wantError)
			}
		})
	}
}

func TestCacheCleanupWritesPollEvidence(t *testing.T) {
	output := t.TempDir()
	states := []string{"complete", "unknown", "missing"}
	calls := 0
	err := waitForProtectedBlobCacheMiss(t.Context(), output, "task-a", "blob-a", time.Second, time.Millisecond, func(context.Context) (string, error) {
		state := states[calls]
		calls++
		return state, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	readErr := errors.New("dependency read failed")
	if err := waitForProtectedBlobCacheMiss(t.Context(), output, "task-b", "blob-b", time.Second, time.Millisecond, func(context.Context) (string, error) {
		return "", readErr
	}); !errors.Is(err, readErr) {
		t.Fatalf("poll error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(output, "cache-cleanup-polls.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var observed []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var snapshot map[string]string
		if err := json.Unmarshal([]byte(line), &snapshot); err != nil || snapshot["observedAt"] == "" {
			t.Fatalf("invalid snapshot %q: %v", line, err)
		}
		observed = append(observed, snapshot["taskId"]+"/"+snapshot["digest"]+"/"+snapshot["cacheState"]+snapshot["error"])
	}
	want := []string{"task-a/blob-a/complete", "task-a/blob-a/unknown", "task-a/blob-a/missing", "task-b/blob-b/dependency read failed"}
	if !slices.Equal(observed, want) {
		t.Fatalf("poll snapshots = %v, want %v", observed, want)
	}
}

func TestCacheCleanupPollHonorsBudgetDuringRead(t *testing.T) {
	err := waitForProtectedBlobCacheMiss(t.Context(), t.TempDir(), "task", "blob", 100*time.Millisecond, time.Millisecond, func(ctx context.Context) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	if err == nil || !strings.Contains(err.Error(), "remained in cache after 100ms") {
		t.Fatalf("poll budget error = %v", err)
	}
}
