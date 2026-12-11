package testkit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCommandBoundsInheritedPipes(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || pid <= 0 {
			return
		}
		if child, err := os.FindProcess(pid); err == nil {
			_ = child.Kill()
			_ = child.Release()
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	_, err := Command(ctx, "sh", "-c", `sleep 10 & printf '%s\n' "$!" > "$1"`, "test-command", pidFile)
	if !errors.Is(err, exec.ErrWaitDelay) || ctx.Err() != nil {
		t.Fatalf("Command = %v (context: %v), want wait delay before context expires", err, ctx.Err())
	}
}
