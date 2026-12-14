package app

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type backgroundProgressMetrics struct {
	wakeHints, wakeEvents    *prometheus.CounterVec
	oldestHint, lastFallback prometheus.Gauge
	hintLatency              prometheus.Histogram
	repairEvents             *prometheus.CounterVec
	repairStarted            prometheus.Gauge
	repairDuration           *prometheus.HistogramVec
	checkpointBytes          *prometheus.CounterVec
	checkpointDuration       *prometheus.HistogramVec
}

func (m *metrics) initBackgroundProgressMetrics() {
	p := &backgroundProgressMetrics{
		wakeHints:          prometheus.NewCounterVec(prometheus.CounterOpts{Name: "registry_hub_object_lease_wake_hints_total", Help: "Directed release hints accepted, coalesced, or dropped by reason."}, []string{"result"}),
		wakeEvents:         prometheus.NewCounterVec(prometheus.CounterOpts{Name: "registry_hub_object_lease_wake_events_total", Help: "Wake scan pages and entry outcomes by lane."}, []string{"kind", "event"}),
		oldestHint:         prometheus.NewGauge(prometheus.GaugeOpts{Name: "registry_hub_object_lease_wake_oldest_unserved_hint_timestamp_seconds", Help: "Unix time of the oldest retained hint awaiting its first scan, or zero."}),
		lastFallback:       prometheus.NewGauge(prometheus.GaugeOpts{Name: "registry_hub_object_lease_wake_last_successful_fallback_timestamp_seconds", Help: "Unix time of the last successful fallback page, or zero."}),
		hintLatency:        prometheus.NewHistogram(prometheus.HistogramOpts{Name: "registry_hub_object_lease_wake_hint_to_scan_seconds", Help: "Time from the earliest retained hint to the first scan attempt of its directed pass.", Buckets: []float64{.01, .05, .1, .25, .5, 1, 2, 5, 10, 15, 30, 60}}),
		repairEvents:       prometheus.NewCounterVec(prometheus.CounterOpts{Name: "registry_hub_notification_repair_events_total", Help: "Notification repair inspections, acknowledged index insertions, deferrals, and slice outcomes."}, []string{"event"}),
		repairStarted:      prometheus.NewGauge(prometheus.GaugeOpts{Name: "registry_hub_notification_repair_round_started_timestamp_seconds", Help: "Unix time at which the unfinished repair round started, or zero."}),
		repairDuration:     prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "registry_hub_notification_repair_round_duration_seconds", Help: "Wall time to finish or abandon traversal of a local repair round or resumed portion.", Buckets: []float64{.1, 1, 5, 15, 30, 60, 120, 300, 600, 1800}}, []string{"result"}),
		checkpointBytes:    prometheus.NewCounterVec(prometheus.CounterOpts{Name: "registry_hub_inventory_checkpoint_write_bytes_total", Help: "Serialized outer inventory checkpoint bytes submitted to storage, including retries."}, []string{"phase"}),
		checkpointDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "registry_hub_inventory_checkpoint_duration_seconds", Help: "Outer inventory checkpoint update duration by bounded phase and result."}, []string{"phase", "result"}),
	}
	m.backgroundProgress = p
	m.registry.MustRegister(p.wakeHints, p.wakeEvents, p.oldestHint, p.lastFallback, p.hintLatency,
		p.repairEvents, p.repairStarted, p.repairDuration, p.checkpointBytes, p.checkpointDuration)
}

func (m *metrics) recordObjectLeaseHint(result string) {
	if m != nil && m.backgroundProgress != nil {
		m.backgroundProgress.wakeHints.WithLabelValues(result).Inc()
	}
}

func (m *metrics) recordObjectLeaseWake(kind, event string) {
	if m != nil && m.backgroundProgress != nil && kind != "" {
		m.backgroundProgress.wakeEvents.WithLabelValues(kind, event).Inc()
	}
}

func (m *metrics) setOldestObjectLeaseHint(at time.Time) {
	if m != nil && m.backgroundProgress != nil {
		var timestamp float64
		if !at.IsZero() {
			timestamp = float64(at.UnixNano()) / 1e9
		}
		m.backgroundProgress.oldestHint.Set(timestamp)
	}
}

func (m *metrics) observeObjectLeaseHint(at, started time.Time) {
	if m != nil && m.backgroundProgress != nil && !at.IsZero() {
		m.backgroundProgress.hintLatency.Observe(max(0, started.Sub(at).Seconds()))
	}
}

func (m *metrics) completeObjectLeasePage(kind string) {
	m.recordObjectLeaseWake(kind, "page_completed")
	if m != nil && m.backgroundProgress != nil && kind == objectLeaseWakeFallback {
		m.backgroundProgress.lastFallback.SetToCurrentTime()
	}
}

func (m *metrics) notificationRepairEvent(event string) {
	if m != nil && m.backgroundProgress != nil {
		m.backgroundProgress.repairEvents.WithLabelValues(event).Inc()
	}
}

func (m *metrics) startNotificationRepairRound(at time.Time) {
	if m != nil && m.backgroundProgress != nil {
		m.backgroundProgress.repairStarted.Set(float64(at.UnixNano()) / 1e9)
	}
}

func (m *metrics) finishNotificationRepairRound(at time.Time, result string) {
	if m != nil && m.backgroundProgress != nil {
		m.backgroundProgress.repairDuration.WithLabelValues(result).Observe(time.Since(at).Seconds())
		m.backgroundProgress.repairStarted.Set(0)
	}
}

type inventoryCheckpointPhaseKey struct{}

func inventoryCheckpointPhase(phase int) string {
	switch phase {
	case 0:
		return "phase_0"
	case 1:
		return "phase_1"
	case 2:
		return "phase_2"
	case 3:
		return "phase_3"
	case 4:
		return "phase_4"
	case 5:
		return "phase_5"
	default:
		return "other"
	}
}

func (m *metrics) recordInventoryCheckpointBytes(ctx context.Context, key string, size int64) {
	if m == nil || m.backgroundProgress == nil || key != inventoryCheckpointKey || size < 0 {
		return
	}
	if phase, ok := ctx.Value(inventoryCheckpointPhaseKey{}).(*int); ok {
		m.backgroundProgress.checkpointBytes.WithLabelValues(inventoryCheckpointPhase(*phase)).Add(float64(size))
	}
}

func (m *metrics) observeInventoryCheckpoint(phase int, started time.Time, err error) {
	if m == nil || m.backgroundProgress == nil {
		return
	}
	result := "success"
	if err != nil {
		result = "error"
	}
	m.backgroundProgress.checkpointDuration.WithLabelValues(inventoryCheckpointPhase(phase), result).Observe(time.Since(started).Seconds())
}
