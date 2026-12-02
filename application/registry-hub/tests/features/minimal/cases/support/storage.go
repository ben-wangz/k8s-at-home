package support

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func PodSpec(workload map[string]any) map[string]any {
	return testkit.Map(testkit.Map(testkit.Map(workload["spec"])["template"])["spec"])
}

func NamedItem(items any, name string) map[string]any {
	for _, raw := range testkit.Slice(items) {
		item := testkit.Map(raw)
		if item["name"] == name {
			return item
		}
	}
	return nil
}

func ReadSolidifiedTask(ctx context.Context, env testkit.CaseContext, taskID, digest string) error {
	response, err := AdminRequest(ctx, env, http.MethodGet, "/api/v1/tasks/"+url.PathEscape(taskID), nil, nil)
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return fmt.Errorf("read task %s: unexpected HTTP status %s", taskID, response.Status)
	}
	var task map[string]any
	if _, err := DecodeJSON(response, 2<<20, &task); err != nil {
		return err
	}
	if task["id"] != taskID || task["status"] != "solidified" || task["rootDigest"] != digest || task["rootPublished"] != true {
		return fmt.Errorf("task %s did not have the expected solidified root %s", taskID, digest)
	}
	return nil
}

func WaitStorageHTTPStatus(ctx context.Context, endpoint string, expected int) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	client := testkit.NewHTTPClient(5*time.Second, nil)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		response, err := testkit.Request(ctx, client, http.MethodGet, endpoint, nil, nil, nil)
		status := 0
		if err == nil {
			status = response.StatusCode
			response.Body.Close()
			if status == expected {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not return %d: last status=%d error=%v: %w", endpoint, expected, status, err, ctx.Err())
		case <-ticker.C:
		}
	}
}
