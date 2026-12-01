package app

import (
	"context"
	"testing"
	"time"
)

func TestBackgroundQueuePriorityIsIndependentOfRoundPollingDelay(t *testing.T) {
	for _, empty := range []bool{true, false} {
		delay := nextQueuePoll(0, empty)
		if delay != time.Second {
			t.Fatal("first round poll delay changed")
		}
		ctx := queueIdleContext(context.Background(), empty)
		if urgentBackgroundKind(ctx, "quota_wake") == empty {
			t.Fatalf("incorrect priority for empty=%t", empty)
		}
		if urgentBackgroundKind(ctx, "history_tasks") {
			t.Fatal("maintenance received active queue priority")
		}
	}
}
