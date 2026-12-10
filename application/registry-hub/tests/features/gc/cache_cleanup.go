package gc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases/support"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func cleanupSolidificationCache(ctx context.Context, environment testkit.CaseContext, taskID, digest string) (map[string]any, error) {
	response, err := support.AdminRequest(ctx, environment, http.MethodPost, "/api/v1/tasks/cleanup", nil, nil)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("cache cleanup returned %d, want 200", response.StatusCode)
	}
	var result map[string]any
	if _, err := support.DecodeJSON(response, 2<<20, &result); err != nil {
		return nil, err
	}
	// Automatic cleanup may win the race; verify the target instead of the deletion count.
	if err := waitForProtectedBlobCacheMiss(ctx, environment.OutputDir, taskID, digest, 8*time.Minute, time.Second, func(ctx context.Context) (string, error) {
		return protectedBlobCacheState(ctx, environment, taskID, digest)
	}); err != nil {
		return nil, err
	}
	result["targetCacheMissing"] = true
	return result, nil
}

func waitForProtectedBlobCacheMiss(ctx context.Context, outputDir, taskID, digest string, budget, interval time.Duration, readState func(context.Context) (string, error)) error {
	pollCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	evidence, err := os.OpenFile(filepath.Join(outputDir, "cache-cleanup-polls.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("open cache cleanup evidence: %w", err)
	}
	defer evidence.Close()
	encoder := json.NewEncoder(evidence)
	lastState := ""
	for pollCtx.Err() == nil {
		state, readErr := readState(pollCtx)
		snapshot := map[string]any{"observedAt": time.Now().UTC(), "taskId": taskID, "digest": digest, "cacheState": state}
		if readErr != nil {
			snapshot["error"] = readErr.Error()
		} else {
			lastState = state
		}
		if err := encoder.Encode(snapshot); err != nil {
			return fmt.Errorf("write cache cleanup evidence: %w", err)
		}
		if pollCtx.Err() != nil {
			break
		}
		if readErr != nil || state == "missing" {
			return readErr
		}
		select {
		case <-pollCtx.Done():
		case <-time.After(interval):
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("protected blob %s remained in cache after %s (last cacheState %q; see cache-cleanup-polls.jsonl)", digest, budget, lastState)
}

func protectedBlobCacheState(ctx context.Context, environment testkit.CaseContext, taskID, digest string) (string, error) {
	response, err := support.AdminRequest(ctx, environment, http.MethodGet, "/api/v1/tasks/"+url.PathEscape(taskID)+"/dependencies?limit=32", nil, nil)
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return "", fmt.Errorf("read protected blob cache evidence returned %d, want 200", response.StatusCode)
	}
	var page map[string]any
	if _, err := support.DecodeJSON(response, 2<<20, &page); err != nil {
		return "", err
	}
	return cacheDependencyState(page, digest)
}

func cacheDependencyState(page map[string]any, digest string) (string, error) {
	if testkit.String(page["consistency"]) != "live" {
		return "", fmt.Errorf("cache cleanup evidence is not live")
	}
	for _, raw := range testkit.Slice(page["items"]) {
		item := testkit.Map(raw)
		if testkit.String(item["digest"]) != digest || testkit.String(item["role"]) != "blob" {
			continue
		}
		state := testkit.String(item["cacheState"])
		if len(testkit.Map(item["readErrors"])) != 0 {
			return state, fmt.Errorf("protected blob cache evidence contains read errors")
		}
		return state, nil
	}
	return "", fmt.Errorf("protected blob %s is absent from the fixture's dependency page", digest)
}
