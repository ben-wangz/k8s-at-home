package app

import (
	"context"
	"errors"
	"registry-hub/internal/artifact"
	"registry-hub/internal/config"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"time"
)

type inventoryCheckpoint struct {
	SchemaVersion        int                       `json:"schemaVersion"`
	Fence                uint64                    `json:"fence"`
	Scan                 inventoryScan             `json:"scan"`
	Build                *inventory.Snapshot       `json:"build"`
	BuildPhase           int                       `json:"buildPhase"`
	BuildToken           string                    `json:"buildToken"`
	BuildPage            *inventory.Cursor         `json:"buildPage,omitempty"`
	ImageBuild           *inventoryImageProgress   `json:"imageBuild,omitempty"`
	ParallelImages       []*inventoryImageProgress `json:"parallelImages,omitempty"`
	ImagesEnrolled       bool                      `json:"imagesEnrolled,omitempty"`
	DeferredImages       []string                  `json:"deferredImages,omitempty"`
	Publications         *inventoryDeltaProgress   `json:"publications,omitempty"`
	PublicationsCaptured bool                      `json:"publicationsCaptured,omitempty"`
	ProgressAt           time.Time                 `json:"progressAt"`
	Steps                uint64                    `json:"steps"`
	ScanStartedAt        time.Time                 `json:"scanStartedAt,omitempty"`
	LastPublishedAt      time.Time                 `json:"lastPublishedAt,omitempty"`
	LastSourceCheckAt    time.Time                 `json:"lastSourceCheckAt,omitempty"`
	LastCompleteAt       time.Time                 `json:"lastCompleteAt,omitempty"`
	LastBuildSeconds     float64                   `json:"lastBuildSeconds"`
	LastRefreshSeconds   float64                   `json:"lastRefreshSeconds"`
	Batch                inventoryBatchProgress    `json:"batch"`
	NextScanAt           time.Time                 `json:"nextScanAt"`
	NextEventScanAt      time.Time                 `json:"nextEventScanAt,omitempty"`
	NextMaintenanceAt    time.Time                 `json:"nextMaintenanceAt"`
	MaintenancePhase     int                       `json:"maintenancePhase,omitempty"`
	NextReconcileAt      time.Time                 `json:"nextReconcileAt,omitempty"`
	FullReconcilePending bool                      `json:"fullReconcilePending,omitempty"`
	Delta                *inventoryDeltaProgress   `json:"delta,omitempty"`
}

func (s *Service) inventoryConfig() config.Inventory {
	if s.cfg.Inventory == (config.Inventory{}) {
		return config.DefaultInventory()
	}
	return s.cfg.Inventory
}

func (s *Service) initializeInventory(ctx context.Context) {
	var installed time.Time
	err := inventory.Update(ctx, s.store, inventory.Prefix+"installed.json", func(value *time.Time) error {
		if value.IsZero() {
			*value = time.Now().UTC()
		}
		installed = *value
		return nil
	})
	if err != nil {
		s.inventoryFailure(err)
		return
	}
	s.inventoryInstalledAt = installed
}

func verifyInventoryManifest(digest string, data []byte) error {
	return artifact.VerifyDigest(digest, data)
}

func (s *Service) runInventory(ctx context.Context) {
	delay := time.Second
	for ctx.Err() == nil {
		leaderCtx, leader, release, err := s.acquireBackgroundLease(ctx, "inventory_builder", s.tasks.Leases(), "inventory/builder", requestID(), time.Minute)
		if err == nil {
			err = s.runInventoryLeader(leaderCtx, leader)
			_ = release()
		}
		if err != nil && !errors.Is(err, lease.ErrHeld) && !errors.Is(err, errBackgroundAdmissionYield) && ctx.Err() == nil {
			s.inventoryFailure(err)
			s.inventoryErrorStatus(ctx, err, delay)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if !errors.Is(err, errBackgroundAdmissionYield) {
			delay = min(delay*2, 5*time.Minute)
		}
	}
}

func (s *Service) runInventoryLeader(ctx context.Context, leader lease.Lease) error {
	ctx = inventory.WithWriteGuard(ctx, func(check context.Context) error {
		return s.tasks.Leases().Validate(check, leader)
	})
	initial, finish, ok := s.beginBackgroundUnit(ctx, "inventory_builder", 15*time.Second)
	if !ok {
		return errBackgroundAdmissionYield
	}
	checkpoint, _, err := inventory.Read[inventoryCheckpoint](initial, s.store, inventory.Prefix+"checkpoint.json")
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		finish()
		return err
	}
	err = s.claimInventory(initial, leader, &checkpoint)
	finish()
	if err != nil {
		return err
	}
	availability := inventoryAvailability{}
	for ctx.Err() == nil {
		if err := s.checkInventoryAvailability(ctx, leader, &checkpoint, &availability); err != nil {
			return err
		}
		if s.inventoryIdle(&checkpoint) {
			s.maintainInventory(ctx, &checkpoint, availability.pendingID())
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
			continue
		}
		batchCtx, cancel := context.WithTimeoutCause(ctx, s.inventoryConfig().BatchTimeout, errInventoryBatchDeadline)
		s.updateWorker("inventory_builder", func(state *workerStatus) {
			state.State = "execution"
			state.RunID = requestID()
			state.LastStartedAt = time.Now().UTC()
			state.ExecutionBudgetSeconds = s.inventoryConfig().BatchTimeout.Seconds()
		})
		started := time.Now()
		err = s.runInventoryBatch(batchCtx, leader, &checkpoint)
		cancel()
		s.updateWorker("inventory_builder", func(state *workerStatus) {
			state.State = "idle"
			state.LastFinishedAt = time.Now().UTC()
			state.ExecutionDurationSeconds = time.Since(started).Seconds()
		})
		if s.metrics != nil && s.metrics.inventory != nil {
			s.metrics.inventory.batch.Observe(time.Since(started).Seconds())
		}
		if err != nil {
			return err
		}
		s.maintainInventory(ctx, &checkpoint, availability.pendingID())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return ctx.Err()
}

func (s *Service) advanceInventory(ctx context.Context, leader lease.Lease, state *inventoryCheckpoint) error {
	if err := s.tasks.Leases().Validate(ctx, leader); err != nil {
		return err
	}
	var buildID string
	lastPublished := state.LastPublishedAt
	if state.Build != nil {
		buildID = state.Build.SnapshotID
		ctx = withStorageReason(ctx, "inventory_snapshot_build")
	} else if !state.Scan.Complete || state.NextReconcileAt.IsZero() || !time.Now().Before(state.NextReconcileAt) {
		ctx = withStorageReason(ctx, "inventory_full_reconcile")
	} else {
		ctx = withStorageReason(ctx, "inventory_refresh")
	}
	budget, _ := ctx.Value(inventoryBudgetKey{}).(*inventoryBudget)
	timeout := s.inventoryConfig().BatchTimeout
	assemblyStep := budget != nil && state.Build != nil && state.BuildPhase == 4 && timeout >= inventoryAssemblyMinBatchTimeout
	if state.Build != nil {
		if err := s.buildInventoryPage(ctx, state); err != nil {
			if canRestartInventoryBuild(state.BuildPhase, err) {
				state.Build = nil
				state.BuildPhase = 0
				state.BuildToken = ""
				state.BuildPage, state.ImageBuild = nil, nil
				state.ParallelImages, state.ImagesEnrolled = nil, false
				state.DeferredImages = nil
				state.Publications, state.PublicationsCaptured = nil, false
				state.Scan.Complete = false
				state.NextScanAt = time.Time{}
			} else {
				return err
			}
		}
	} else if !s.inventoryIdle(state) {
		if state.ScanStartedAt.IsZero() {
			state.ScanStartedAt = time.Now().UTC()
			s.inventoryDirty.Store(false)
		}
		sourceCtx := context.WithValue(ctx, inventoryLeaderContextKey{}, leader)
		ready, err := s.advanceInventorySources(sourceCtx, state)
		if err != nil {
			return err
		}
		if ready {
			writer := s.inventory.NewWriter(time.Now().UTC(), s.inventoryConfig().SnapshotRetention, leader.FencingToken)
			writer.Snapshot.LastSourceCheckAt = state.LastSourceCheckAt
			state.Build = &writer.Snapshot
			gate, err := s.inventoryEpoch(ctx)
			if err != nil {
				return err
			}
			state.Build.GCEpoch = gate.Epoch
			state.BuildPhase = 0
			state.BuildToken = ""
			state.BuildPage, state.ImageBuild = nil, nil
			state.ParallelImages, state.ImagesEnrolled = nil, false
			state.DeferredImages = nil
			state.Publications, state.PublicationsCaptured = nil, false
			state.NextScanAt = time.Now().Add(s.inventoryConfig().RefreshInterval)
		}
	}
	if assemblyStep && state.BuildPhase == 5 && !inventoryHasTime(ctx, budget.assemblyCheckpointReserve(timeout)) {
		// The next batch can reconstruct the finished snapshot from assembly.json.
		// Publication requires a persisted phase transition.
		state.BuildPhase = 4
		return nil
	}
	if err := s.recordInventoryProgress(ctx, leader, state, budget, assemblyStep); err != nil {
		return err
	}
	if buildID != "" && state.Build == nil && !lastPublished.Equal(state.LastPublishedAt) {
		if err := s.cleanupPublishedInventoryInputs(ctx, buildID); err != nil {
			s.backgroundEvent("inventory_builder", "published_inputs_cleanup_failed", err)
		}
	}
	return nil
}

func canRestartInventoryBuild(phase int, err error) bool {
	if phase == 4 && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, storage.ErrUnknownCommit)) {
		return false
	}
	return errors.Is(err, storage.ErrConditionFailed)
}
