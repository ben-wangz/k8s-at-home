package config

import (
	"testing"
	"time"
)

func TestBackgroundDefaultsQueueLeaseAndCheckpointPacing(t *testing.T) {
	got := (Background{}).Effective()
	if got.QueueLeaseTTL != 30*time.Second || got.QueueLeaseRenewal != 10*time.Second ||
		got.QueueCheckpointInterval != 30*time.Second || got.MetricsReconcileInterval != time.Minute {
		t.Fatalf("background defaults = %+v", got)
	}
}

func TestBackgroundRejectsUnsafeLeaseAndCheckpointIntervals(t *testing.T) {
	for name, cfg := range map[string]Background{
		"renewal too frequent": {QueueLeaseTTL: 30 * time.Second, QueueLeaseRenewal: 500 * time.Millisecond},
		"renewal too slow":     {QueueLeaseTTL: 30 * time.Second, QueueLeaseRenewal: 11 * time.Second},
		"checkpoint too frequent": {
			QueueCheckpointInterval: 29 * time.Second,
		},
		"metrics reconcile too frequent": {
			MetricsReconcileInterval: 59 * time.Second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := cfg.validate(); err == nil {
				t.Fatalf("unsafe background configuration accepted: %+v", cfg)
			}
		})
	}
}
