package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"registry-hub/internal/artifact"
	"registry-hub/internal/config"
	"registry-hub/internal/diagnostics"
	"registry-hub/internal/distribution"
	"registry-hub/internal/download"
	"registry-hub/internal/inventory"
	"registry-hub/internal/scheduler"
	"registry-hub/internal/storage"
	"registry-hub/internal/tasks"
	"registry-hub/internal/upstream"
	"sync"
	"sync/atomic"
	"time"
)

type upstreamRequester interface {
	Do(context.Context, string, string, string, string, url.Values, http.Header) (*http.Response, error)
	Close()
}

type Service struct {
	cfg                     config.Config
	logger                  *slog.Logger
	store                   storage.Store
	registry                *distribution.Client
	upstream                upstreamRequester
	cache                   *artifact.Cache
	downloader              *download.Manager
	downloadOnce            sync.Once
	tasks                   *tasks.Manager
	records                 *tasks.Records
	inventory               *inventory.Repository
	inventoryDirty          atomic.Bool
	inventoryReconcile      atomic.Bool
	inventoryInstalledAt    time.Time
	gate                    *writeGate
	uploads                 *uploadSessions
	metrics                 *metrics
	cursorKey               []byte
	ready                   atomic.Bool
	cacheProtectionReady    atomic.Bool
	recoveryStarting        atomic.Bool
	ctx                     context.Context
	cancel                  context.CancelFunc
	clientSlots             chan struct{}
	noAuthSlots             chan struct{}
	pushSlots               chan struct{}
	upstreamSlots           chan struct{}
	solidificationSlots     chan struct{}
	blobIntentEvents        chan tasks.BlobIdentity
	protectionTaskWaits     protectionTaskWaits
	cacheIntentRescan       atomic.Bool
	solidificationMu        sync.Mutex
	protectionRecoveryMu    sync.Mutex
	newSolidifications      int
	referrerRepairs         int
	repairPending           bool
	upstreamPerKey          [256]chan struct{}
	limiter                 *requestLimiter
	gc                      *gcController
	storageHealthy          atomic.Bool
	payloadProbe            func(context.Context) error
	registryHealthy         atomic.Bool
	storageProbeAt          atomic.Int64
	registryProbeAt         atomic.Int64
	storageProbeSuccess     atomic.Int64
	registryProbeSuccess    atomic.Int64
	nativeMu                sync.Mutex
	nativeCache             map[string]nativeReferrerCapability
	closeOnce               sync.Once
	background              sync.WaitGroup
	backgroundSlots         chan struct{}
	backgroundScheduler     *scheduler.Scheduler
	cleanupTimers           *cleanupTimers
	queueCheckpoints        *queueCheckpointBuffer
	backgroundReady         map[string]chan struct{}
	objectLeaseWakes        chan objectLeaseWakeHint
	objectLeasePageRunning  atomic.Bool
	backgroundWake          map[string]chan struct{}
	backgroundRetryWake     map[string]chan struct{}
	collectorSlots          chan struct{}
	collectorPace           <-chan time.Time
	projectionBacklog       atomic.Bool
	workerMu                sync.Mutex
	workerStates            map[string]workerStatus
	startedAt               time.Time
	instanceID              string
	diagnosticEvents        chan diagnostics.Event
	diagnosticEventsDropped atomic.Uint64
	diagnosticWorkWakes     diagnosticWorkWakeBatch
	diagnosticSourceWakes   chan diagnosticSourceWake
	diagnosticSourceWakeMu  sync.Mutex
	diagnosticSourcePending map[string]struct{}
	diagnosticBatchWake     chan struct{}
	diagnosticBatchBackoff  diagnosticPartitionBackoff
	diagnosticSealBackoff   diagnosticPartitionBackoff
	diagnosticSourceDrops   atomic.Uint64
	diagnosticSourceErrors  atomic.Uint64
	logRecordsDropped       func() uint64
}

func New(cfg config.Config, logger *slog.Logger) (*Service, error) {
	cfg.Diagnostics = cfg.Diagnostics.WithDefaults()
	if err := cfg.Diagnostics.Profiling.Validate(); err != nil {
		return nil, err
	}
	serviceMetrics := newMetrics()
	backendStore, err := openServiceStore(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	payloadProbe := backendStore.CheckPayload
	controlled := &recoveryStore{Store: backendStore}
	var store storage.Store = newObservedStore(controlled, serviceMetrics, logger)
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 30*time.Second)
	err = probeBackendStorage(probeCtx, context.Background(), store, payloadProbe)
	probeCancel()
	if err != nil {
		logger.Warn("storage conditional operation probe failed", "backend", cfg.StorageBackend, "error_class", "storage")
		_ = store.Close()
		return nil, err
	}
	cursorKey, err := loadCursorKey(context.Background(), store)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	registry, err := distribution.New(cfg)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	registry.SetObserver(func(event, result string) {
		if event == "api_error" {
			serviceMetrics.recordDistributionError(result)
		}
	})
	registry.SetHTTPAttemptObserver(serviceMetrics.recordRegistryHTTPAttempt)
	registryCtx, registryCancel := context.WithTimeout(context.Background(), 90*time.Second)
	err = pingWithRetry(registryCtx, registry.Ping, time.Second)
	registryCancel()
	if err != nil {
		registry.Close()
		_ = store.Close()
		return nil, err
	}
	remote, err := upstream.New(cfg)
	if err != nil {
		registry.Close()
		_ = store.Close()
		return nil, err
	}
	remote.SetObserver(serviceMetrics.recordEvent)
	gate, err := newWriteGate(context.Background(), store)
	if err != nil {
		remote.Close()
		registry.Close()
		_ = store.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	gate.recovery = controlled
	controlled.blocked.Store(true)
	service := &Service{
		startedAt: time.Now().UTC(), instanceID: requestID(), diagnosticEvents: make(chan diagnostics.Event, 256), diagnosticSourceWakes: make(chan diagnosticSourceWake, 256), diagnosticSourcePending: make(map[string]struct{}), diagnosticBatchWake: make(chan struct{}, 1),
		cfg: cfg, logger: logger, store: store, registry: registry, upstream: remote,
		payloadProbe: payloadProbe,
		cache:        artifact.NewCache(store), gate: gate, metrics: serviceMetrics, cursorKey: cursorKey, ctx: ctx, cancel: cancel,
		records:     tasks.NewRecords(store),
		clientSlots: make(chan struct{}, 128), noAuthSlots: make(chan struct{}, 16),
		pushSlots: make(chan struct{}, 16), upstreamSlots: make(chan struct{}, 32),
		solidificationSlots: make(chan struct{}, cfg.Limits.Workers),
		blobIntentEvents:    make(chan tasks.BlobIdentity, 256),
		objectLeaseWakes:    make(chan objectLeaseWakeHint, objectLeaseWakeLimit),
		limiter:             newRequestLimiter(cfg.Limits.GlobalRate, cfg.Limits.GlobalBurst, cfg.Limits.NoAuthRate, cfg.Limits.NoAuthBurst), nativeCache: make(map[string]nativeReferrerCapability),
	}
	if logger != nil {
		if counter, ok := logger.Handler().(interface{ Dropped() uint64 }); ok {
			service.logRecordsDropped = counter.Dropped
		}
	}
	service.inventory = &inventory.Repository{Store: store}
	service.recoveryStarting.Store(true)
	service.cache.EnableInventoryTracking()
	service.initializeInventory(ctx)
	service.initializeStorageAttemptObserver(store)
	remote.SetHTTPAttemptObserver(service.recordUpstreamHTTPAttempt)
	if observed, ok := store.(*observedStore); ok {
		observed.inventoryNotify = func() { service.inventoryDirty.Store(true) }
		observed.inventoryChange = service.recordInventoryChange
		observed.backgroundNotify = service.signalBackgroundScans
		observed.objectLeaseReleased = service.signalObjectLeaseRelease
		observed.diagnosticFailure = service.recordDiagnosticStorageFailure
	}
	for index := range service.upstreamPerKey {
		service.upstreamPerKey[index] = make(chan struct{}, 8)
	}
	service.records.SetMaxBlobIntents(cfg.Solidification.MaxBlobIntents)
	service.records.SetIdleTimeout(cfg.Solidification.IdleTimeout)
	service.storageHealthy.Store(true)
	service.registryHealthy.Store(true)
	service.gc, err = newGCController(service)
	if err != nil {
		cancel()
		remote.Close()
		registry.Close()
		_ = store.Close()
		return nil, err
	}
	processor := &solidifier{service: service, cfg: cfg, cache: service.cache, store: store, registry: registry, upstream: remote, gate: gate}
	service.tasks, err = tasks.NewManager(store, cfg.Limits.Workers, cfg.Limits.PendingTasks, processor)
	if err != nil {
		cancel()
		remote.Close()
		registry.Close()
		_ = store.Close()
		return nil, err
	}
	service.tasks.SetMaxWaitingRoots(cfg.Solidification.MaxWaitingRoots)
	service.tasks.SetIdleTimeout(cfg.Solidification.IdleTimeout)
	_ = service.tasks.PauseForRecovery(ctx)
	processor.tasks = service.tasks
	service.uploads = newUploadSessions(store, registry, service.tasks.Leases(), cfg.Limits.UploadIdleTimeout, cfg.Limits.UploadMaxLifetime)
	service.uploads.attemptObserver = service.emitDiagnosticEvent
	service.cache.SetOrphanProtection(service.protectCacheObject)
	service.startBackgroundWorkers(ctx, backendStore)
	service.tasks.Start(ctx)
	service.metrics.setGateState(gate.State().State)
	service.refreshReadiness()
	return service, nil
}
