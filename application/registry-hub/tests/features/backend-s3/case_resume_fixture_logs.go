package backends3

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func resumeFixtureLogs(ctx context.Context, environment testkit.CaseContext, since time.Time) ([]string, error) {
	result, err := testkit.Command(ctx, "kubectl", "-n", environment.Namespace,
		"logs", "pod/"+environment.Release+"-external-upstream-proxy", "-c", "proxy",
		"--since-time="+since.UTC().Format(time.RFC3339Nano), "--tail=20000")
	if err != nil {
		return nil, err
	}
	marker := "resume_fixture reference=resume-s3 "
	var lines []string
	for _, line := range strings.Split(string(result.Stdout), "\n") {
		if strings.Contains(line, marker) {
			lines = append(lines, line)
		}
	}
	return lines, nil
}

func resumeRangeOffsets(lines []string) []int64 {
	var offsets []int64
	for _, line := range lines {
		marker := `range="bytes=`
		start := strings.Index(line, marker)
		if start < 0 {
			continue
		}
		value := line[start+len(marker):]
		end := strings.IndexByte(value, '-')
		if end < 0 {
			continue
		}
		offset, err := strconv.ParseInt(value[:end], 10, 64)
		if err == nil {
			offsets = append(offsets, offset)
		}
	}
	return offsets
}

func sameOffsets(offsets []int64, expected int64) bool {
	if len(offsets) == 0 {
		return false
	}
	for _, offset := range offsets {
		if offset != expected {
			return false
		}
	}
	return true
}

func countLogStatus(lines []string, status string) int {
	count := 0
	for _, line := range lines {
		if strings.Contains(line, status) {
			count++
		}
	}
	return count
}
