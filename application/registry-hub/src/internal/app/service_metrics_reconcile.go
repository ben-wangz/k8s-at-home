package app

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"registry-hub/internal/artifact"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
	"registry-hub/internal/storage/splitstore"
	"registry-hub/internal/tasks"
)

const metricsSnapshotKey = "background/v1/metrics-snapshot.json"
const metricsLeaseKey = "background/statistics/aggregate"

var metricFamilies = []string{"tasks", "cache", "intents", "protection"}

type reconciledMetrics struct {
	Fence    uint64                          `json:"fence"`
	RoundAt  time.Time                       `json:"roundAt"`
	Statuses map[string]backgroundScanStatus `json:"statuses"`
	Values   map[string]json.RawMessage      `json:"values"`
}

type protectionMetricTotals struct {
	Counts, Blockers map[string]float64
}

func (s *Service) runReconciledMetrics(ctx context.Context, database *splitstore.Store) {
	manager := lease.NewManager(s.store)
	var lastPublished time.Time
	for ctx.Err() == nil {
		bounded, cancel := context.WithTimeout(ctx, backgroundLeaseCallBudget)
		snapshot, _, err := inventory.Read[reconciledMetrics](bounded, s.store, metricsSnapshotKey)
		if err == nil && snapshot.RoundAt.After(lastPublished) {
			s.publishReconciledMetrics(snapshot)
			lastPublished = snapshot.RoundAt
		}
		var holder lease.Lease
		if err == nil || errors.Is(err, storage.ErrNotFound) {
			holder, err = manager.Acquire(bounded, metricsLeaseKey, s.instanceID+"/"+requestID(), time.Minute)
		}
		cancel()
		if err == nil {
			leader, _, release, _ := s.holdBackgroundLease(ctx, "statistics_aggregate", manager, holder, time.Minute)
			s.runReconciledMetricsLeader(leader, database, manager, holder, snapshot)
			_ = release()
		} else if !errors.Is(err, lease.ErrHeld) && ctx.Err() == nil {
			s.backgroundEvent("statistics_aggregate", "lease_failed", err)
		}
		if !waitMetricRound(ctx, 5*time.Second) {
			return
		}
	}
}

func waitMetricRound(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(max(0, delay))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *Service) runReconciledMetricsLeader(ctx context.Context, database *splitstore.Store, manager *lease.Manager, holder lease.Lease, snapshot reconciledMetrics) {
	interval := s.cfg.Background.Effective().MetricsReconcileInterval
	for waitMetricRound(ctx, time.Until(snapshot.RoundAt.Add(interval))) {
		next := s.buildMetricsSnapshot(ctx, database, holder, snapshot, interval)
		bounded, cancel := context.WithTimeout(ctx, backgroundLeaseCallBudget)
		bounded = inventory.WithWriteGuard(bounded, func(ctx context.Context) error { return manager.Validate(ctx, holder) })
		err := inventory.Update(bounded, s.store, metricsSnapshotKey, func(current *reconciledMetrics) error {
			if current.Fence > holder.FencingToken {
				return lease.ErrLost
			}
			*current = next
			return nil
		})
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				s.backgroundEvent("statistics_aggregate", "checkpoint_failed", err)
			}
			return
		}
		snapshot = next
		s.publishReconciledMetrics(next)
	}
}

func (s *Service) buildMetricsSnapshot(ctx context.Context, database *splitstore.Store, holder lease.Lease, prior reconciledMetrics, interval time.Duration) reconciledMetrics {
	now := time.Now().UTC()
	result := reconciledMetrics{Fence: holder.FencingToken, RoundAt: now, Statuses: maps.Clone(prior.Statuses), Values: maps.Clone(prior.Values)}
	if result.Statuses == nil {
		result.Statuses = make(map[string]backgroundScanStatus, len(metricFamilies))
	}
	if result.Values == nil {
		result.Values = make(map[string]json.RawMessage, len(metricFamilies))
	}
	for _, family := range metricFamilies {
		budget := 10 * time.Second
		if family == "cache" {
			budget = 30 * time.Second
		}
		bounded, cancel := context.WithTimeout(ctx, budget)
		data, counts, err := collectMetricFamily(bounded, database, family, now)
		cancel()
		status := result.Statuses[family]
		status.Fence, status.Owner, status.RunID = holder.FencingToken, holder.Owner, requestID()
		status.Resumability, status.StartedAt, status.NextScanAt = "aggregate_query", now, now.Add(interval)
		status.LastScanCompletedAt = time.Now().UTC()
		status.Complete = err == nil
		if err == nil {
			status.ObservedAt, status.LastSuccessAt, status.ProgressAt = now, status.LastScanCompletedAt, status.LastScanCompletedAt
			status.LastEntityProgressAt = status.ProgressAt
			status.Counts, status.Processed = counts, 0
			for _, count := range counts {
				status.Processed += uint64(count)
			}
			status.ErrorRecovered = !status.ErrorAt.IsZero()
			status.LastSuccessfulRound++
			result.Values[family] = data
		} else {
			status.ErrorAt, status.ErrorClass, status.ErrorRecovered = time.Now().UTC(), diagnosticReason(err), false
			if ctx.Err() == nil {
				s.backgroundEvent("statistics_"+family, "scan_failed", err)
			}
		}
		status.CheckpointAt, status.LastHeartbeatAt = status.LastScanCompletedAt, status.LastScanCompletedAt
		result.Statuses[family] = status
		s.metrics.recordBackgroundScanRound("statistics_"+family, err == nil)
	}
	return result
}

func collectMetricFamily(ctx context.Context, database *splitstore.Store, kind string, now time.Time) (json.RawMessage, map[string]int64, error) {
	if kind == "cache" {
		totals, err := database.CacheMetricTotals(ctx, now.Add(-time.Hour))
		if err != nil {
			return nil, nil, err
		}
		data, err := json.Marshal(artifact.CacheStats(totals))
		return data, map[string]int64{"objects": totals.Objects, "orphans": totals.Orphans, "staging": totals.Staging}, err
	}
	groups, err := database.MetricGroups(ctx, kind)
	if err != nil {
		return nil, nil, err
	}
	var totals any
	counts := map[string]int64{}
	switch kind {
	case "tasks":
		taskTotals := newTaskMetricTotals()
		for _, group := range groups {
			labels := group.Labels
			taskTotals.addCount(tasks.Task{Status: tasks.State(labels[0]), Authority: labels[1], Kind: tasks.Kind(labels[2]), Phase: labels[3], WaitReason: labels[4], CancelRequested: metricBool(labels[5]), CancelPhase: labels[6], RecoveryReason: labels[7], ErrorClass: labels[8]}, int(group.Count), float64(group.Weight))
			counts[labels[0]] += group.Count
		}
		totals = taskTotals
	case "intents":
		for _, group := range groups {
			counts[stableBlobIntentState(tasks.BlobIntentState(group.Labels[0]))] += group.Count
		}
		totals = counts
	case "protection":
		totals = aggregateProtectionMetrics(groups, counts)
	}
	data, err := json.Marshal(totals)
	return data, counts, err
}

func aggregateProtectionMetrics(groups []dbstate.MetricGroup, counts map[string]int64) protectionMetricTotals {
	totals := protectionMetricTotals{map[string]float64{}, map[string]float64{}}
	for _, group := range groups {
		labels := group.Labels
		state, reason := protectionMetricLabels(protectionSessionRecord{State: labels[0], UncertainRemoteResult: metricBool(labels[1]), RecoveryReason: labels[2], MayContainUnanchored: metricBool(labels[3])})
		totals.Counts[state] += float64(group.Count)
		totals.Blockers[reason] += float64(group.Count)
		counts[state] += group.Count
	}
	return totals
}

func metricBool(value string) bool { return value == "true" || value == "1" }

func (s *Service) publishReconciledMetrics(snapshot reconciledMetrics) {
	var taskTotals taskMetricTotals
	if json.Unmarshal(snapshot.Values["tasks"], &taskTotals) == nil {
		s.publishTaskMetricTotals(&taskTotals)
	}
	var cache artifact.CacheStats
	if json.Unmarshal(snapshot.Values["cache"], &cache) == nil {
		s.metrics.setCacheStats(cache)
	}
	var intents map[string]int64
	if json.Unmarshal(snapshot.Values["intents"], &intents) == nil {
		s.metrics.blobIntentLimit.Set(float64(s.cfg.Solidification.MaxBlobIntents))
		for _, state := range blobIntentMetricStates {
			s.metrics.blobIntents.WithLabelValues(state).Set(float64(intents[state]))
		}
	}
	var protection protectionMetricTotals
	if json.Unmarshal(snapshot.Values["protection"], &protection) == nil {
		s.publishProtectionMetricTotals(protection)
	}
}
