package app

import (
	"registry-hub/internal/scheduler"

	"github.com/prometheus/client_golang/prometheus"
)

func (s *Service) registerBackgroundSchedulerMetrics() {
	if s.metrics == nil {
		return
	}
	for class, name := range map[scheduler.Class]string{scheduler.Ordinary: "ordinary", scheduler.Cleanup: "cleanup"} {
		for urgent, urgency := range map[bool]string{false: "normal", true: "urgent"} {
			s.metrics.registry.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "registry_hub_background_scheduler_grants_total", Help: "Committed shared scheduler grants after required resources are acquired.",
				ConstLabels: prometheus.Labels{"class": name, "urgency": urgency},
			}, func() float64 { return float64(s.backgroundScheduler.Grants(class, urgent)) }))
		}
		for _, metric := range []struct {
			name, help string
			value      func(scheduler.QueueStatus) float64
		}{
			{"pending", "Units queued for background admission.", func(status scheduler.QueueStatus) float64 { return float64(status.Pending) }},
			{"blocked", "Queued units waiting for an external resource.", func(status scheduler.QueueStatus) float64 { return float64(status.Blocked) }},
			{"running", "Background units holding a scheduler permit.", func(status scheduler.QueueStatus) float64 { return float64(status.Running) }},
			{"oldest_wait_seconds", "Age of the oldest background admission request.", func(status scheduler.QueueStatus) float64 { return status.OldestWait.Seconds() }},
		} {
			s.metrics.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Name: "registry_hub_background_scheduler_" + metric.name, Help: metric.help,
				ConstLabels: prometheus.Labels{"class": name},
			}, func() float64 { return metric.value(s.backgroundScheduler.Status(class)) }))
		}
	}
}
