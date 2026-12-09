package config

import (
	"errors"
	"time"
)

type Background struct {
	QueueLeaseTTL, QueueLeaseRenewal, QueueCheckpointInterval, MetricsReconcileInterval time.Duration
}

func (c Background) Effective() Background {
	if c.QueueLeaseTTL == 0 {
		c.QueueLeaseTTL = 30 * time.Second
	}
	if c.QueueLeaseRenewal == 0 {
		c.QueueLeaseRenewal = c.QueueLeaseTTL / 3
	}
	if c.QueueCheckpointInterval == 0 {
		c.QueueCheckpointInterval = 30 * time.Second
	}
	if c.MetricsReconcileInterval == 0 {
		c.MetricsReconcileInterval = time.Minute
	}
	return c
}

func (c Background) validate() error {
	c = c.Effective()
	if c.QueueLeaseTTL < 3*time.Second || c.QueueLeaseRenewal < time.Second || c.QueueLeaseRenewal > c.QueueLeaseTTL/3 {
		return errors.New("queue lease renewal must be at least one second and at most one third of the lease TTL")
	}
	if c.QueueCheckpointInterval < 30*time.Second || c.MetricsReconcileInterval < time.Minute {
		return errors.New("queue checkpoint and metrics reconciliation intervals must be at least 30 and 60 seconds, respectively")
	}
	return nil
}
