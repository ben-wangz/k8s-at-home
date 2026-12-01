package app

import (
	"testing"
	"time"
)

func TestCleanupQueueAlertOpensRecoversAndHonorsCooldown(t *testing.T) {
	alert := cleanupQueueAlert{}
	now := time.Now()
	if event, changed := alert.observe(now, cleanupQueueAlertAge); !changed || event.Reason != "cleanup_queue_wait_overdue" {
		t.Fatalf("overdue transition = %+v, %t", event, changed)
	}
	if _, changed := alert.observe(now.Add(time.Minute), cleanupQueueAlertAge); changed {
		t.Fatal("continuous overdue queue repeated the alert")
	}
	if event, changed := alert.observe(now.Add(2*time.Minute), 0); !changed || event.Reason != "cleanup_queue_wait_recovered" {
		t.Fatalf("recovery transition = %+v, %t", event, changed)
	}
	if _, changed := alert.observe(now.Add(3*time.Minute), cleanupQueueAlertAge); changed {
		t.Fatal("recovery reopened the alert during cooldown")
	}
	if event, changed := alert.observe(now.Add(7*time.Minute), cleanupQueueAlertAge); !changed || event.Reason != "cleanup_queue_wait_overdue" {
		t.Fatalf("post-cooldown transition = %+v, %t", event, changed)
	}
}
