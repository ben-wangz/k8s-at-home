package app

import (
	"context"
	"time"

	"registry-hub/internal/scheduler"
	"registry-hub/internal/storage/splitstore"
)

func (s *Service) startBackgroundWorkers(ctx context.Context, database *splitstore.Store) {
	s.backgroundScheduler = scheduler.New(2, 1, true)
	s.cleanupTimers = newCleanupTimers()
	s.registerBackgroundSchedulerMetrics()
	s.queueCheckpoints = &queueCheckpointBuffer{pending: map[string]*pendingQueueCheckpoint{}}
	s.backgroundReady = map[string]chan struct{}{}
	s.diagnosticWorkWakes.ready = make(chan struct{}, 1)
	s.backgroundWake = newBackgroundScanWakeChannels()
	s.backgroundRetryWake = newBackgroundRetryWakeChannels()
	s.collectorSlots = make(chan struct{}, 1)
	collectorPace := time.NewTicker(250 * time.Millisecond)
	s.collectorPace = collectorPace.C
	s.cache.SetProjectionRetention(s.retainUnprojectedManifest)
	workers := []func(context.Context){s.runInventory, s.watchReadiness, s.refreshMetrics, s.runReferrerRepairs, s.runCacheCleanup, s.runBlobIntentReconciliation, s.runBackgroundReconciliation, s.runHealthProbes}
	workers = append(workers, func(ctx context.Context) { s.runReconciledMetrics(ctx, database) })
	workers = append(workers, s.runDiagnosticHistory, s.runQueueCheckpointWriter)
	workers = append(workers, s.runStorageInventory)
	workers = append(workers, s.runDiagnosticEventSink)
	workers = append(workers, s.runDiagnosticSourceWakeSink, s.runDiagnosticWorkWakeBatch)
	workers = append(workers, s.runDiagnosticRetention)
	workers = append(workers, s.runRetryRequestRetention, s.runObjectLeaseWakes)
	workers = append(workers, s.cleanupTimers.run)
	workers = append(workers, func(ctx context.Context) {
		defer collectorPace.Stop()
		s.runBackgroundScheduler(ctx)
	})
	queues := []struct {
		kind string
		step backgroundStep
	}{{"inventory", s.projectManifestStep}, {"execution", s.projectExecutionStep}, {"download_cleanup", s.cleanupDownloadStep}, {"notify", s.notificationBatch}, {"wake_root", s.wakeRootStep}, {"terminal_cleanup", s.terminalCleanupStep}, {"quota_wake", s.quotaWakeStep}, {"cache_verification", s.cacheVerificationStep}, {"distribution_verification", s.distributionVerificationStep}, {historyCleanupWorkKind, s.historyCleanupStep}, {historyCleanupPreviewKind, s.historyCleanupRangePreviewStep}}
	for _, queue := range queues {
		s.backgroundReady[queue.kind] = make(chan struct{}, 1)
		workers = append(workers, func(ctx context.Context) { s.runBackgroundQueue(ctx, queue.kind, queue.step) })
	}
	for _, worker := range workers {
		s.background.Add(1)
		go func() { defer s.background.Done(); worker(ctx) }()
	}
}
