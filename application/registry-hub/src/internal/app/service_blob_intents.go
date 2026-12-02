package app

import (
	"context"
	"errors"
	"registry-hub/internal/artifact"
	"registry-hub/internal/route"
	"registry-hub/internal/storage"
	"registry-hub/internal/tasks"
)

func (s *Service) ensureBlobIntent(ctx context.Context, routed route.Route) (tasks.BlobIntent, error) {
	return s.ensureBlobIntentForIdentity(ctx, tasks.BlobIdentity{
		Authority: routed.Upstream, Repository: routed.RemoteRepo, Digest: routed.Reference,
	})
}

func (s *Service) ensureBlobIntentForIdentity(ctx context.Context, identity tasks.BlobIdentity) (tasks.BlobIntent, error) {
	if s.records == nil {
		return tasks.BlobIntent{}, errors.New("solidification intent store is unavailable")
	}
	current, currentErr := s.records.GetBlobIntentByIdentity(ctx, identity)
	if currentErr != nil && !errors.Is(currentErr, storage.ErrNotFound) {
		return tasks.BlobIntent{}, currentErr
	}
	if currentErr == nil && (current.State == tasks.IntentFailed || current.State == tasks.IntentCancelled) && current.ProtectionSessionID != "" {
		settled, settleErr := s.clearReleasedTerminalBlobIntentProtection(ctx, current)
		if settleErr != nil {
			return tasks.BlobIntent{}, blobIntentCleanupWait(settleErr)
		}
		if !settled {
			return tasks.BlobIntent{}, blobIntentCleanupWait(nil)
		}
	}
	generation, err := s.prepareBlobDemandGeneration(ctx, identity)
	if err != nil {
		return tasks.BlobIntent{}, err
	}
	intent, _, err := s.records.EnsureBlobIntent(ctx, identity, generation.Generation, "")
	if err != nil {
		return tasks.BlobIntent{}, err
	}
	if err := s.records.LinkBlobDemand(ctx, intent.ID, intent.ID); err != nil {
		return tasks.BlobIntent{}, err
	}
	return intent, nil
}

func (s *Service) activateBlobIntent(ctx context.Context, intent tasks.BlobIntent, cached artifact.CachedObject) error {
	ready, err := s.records.SetBlobIntentReady(ctx, intent.ID, cached.MediaType, cached.DataVersion, cached.Size)
	if err != nil {
		return err
	}
	if ready.ID != intent.ID {
		if err := s.records.LinkBlobDemand(ctx, ready.ID, ready.ID); err != nil {
			return err
		}
	}
	if ready.State == tasks.IntentAnchored || ready.State == tasks.IntentVerified {
		return nil
	}
	if ready.State != tasks.IntentReady && ready.State != tasks.IntentRetryWait {
		return nil
	}
	blobTask, _, enqueueErr := s.enqueueBlobIntent(ctx, ready)
	if enqueueErr != nil && s.logger != nil {
		s.logger.Warn("blob intent is ready but task admission is deferred", "intent_id", ready.ID, "error_class", "queue")
	} else {
		ready.ID = blobTask.ID
		if blobTask.Status == tasks.VerifiedLocal || blobTask.Status == tasks.WaitingDeps && blobTask.WaitReason == "manifest_scope_admission" {
			_, _ = s.tasks.Wake(ctx, blobTask.ID)
		}
	}
	s.wakeBlobDemandRoots(ctx, ready.ID)
	return nil
}

func (s *Service) enqueueBlobIntent(ctx context.Context, intent tasks.BlobIntent) (tasks.Task, bool, error) {
	if intent.ID == "" {
		return tasks.Task{}, false, errors.New("blob intent ID is empty")
	}
	var task tasks.Task
	var created bool
	err := s.records.WithBlobDemandLock(ctx, intent.ID, func(ctx context.Context) error {
		var err error
		task, created, err = s.enqueueBlobIntentLocked(ctx, intent)
		return err
	})
	return task, created, err
}

func (s *Service) enqueueBlobIntentLocked(ctx context.Context, intent tasks.BlobIntent) (tasks.Task, bool, error) {
	current, err := s.records.GetBlobIntentByIdentity(ctx, intent.Identity)
	if err != nil {
		return tasks.Task{}, false, err
	}
	if current.ID != intent.ID || current.State != tasks.IntentReady && current.State != tasks.IntentRetryWait && current.State != tasks.IntentWaitingQuota {
		return tasks.Task{}, false, storage.ErrConditionFailed
	}
	intent = current
	existing, err := s.tasks.Get(ctx, intent.ID)
	if err == nil {
		if err := validateExistingBlobTask(existing, intent); err != nil {
			return tasks.Task{}, false, err
		}
		if isTerminalTask(existing.Status) {
			return tasks.Task{}, false, storage.ErrConditionFailed
		}
	} else if !errors.Is(err, storage.ErrNotFound) {
		return tasks.Task{}, false, err
	}
	var session protectionSessionRecord
	protected := false
	if intent.ProtectionSessionID != "" {
		if s.gate.State().RecoveryBarrier {
			return tasks.Task{}, false, ErrRecoveryBarrier
		}
		var active bool
		var err error
		session, active, err = s.gate.protectionSession(ctx, intent.ProtectionSessionID)
		if err != nil {
			return tasks.Task{}, false, err
		}
		if !active {
			persisted, readErr := s.gate.readProtectionSession(ctx, intent.ProtectionSessionID)
			if errors.Is(readErr, storage.ErrNotFound) {
				barrierErr := s.gate.SetRecoveryBarrier(ctx, "blob_owner_unknown")
				return tasks.Task{}, false, errors.Join(ErrRecoveryBarrier, barrierErr)
			}
			if readErr != nil {
				return tasks.Task{}, false, readErr
			}
			switch persisted.State {
			case "transferred":
				return tasks.Task{}, false, ErrRecoveryBarrier
			case "released":
				if persisted.TerminalReason == "anchored" {
					return tasks.Task{}, false, ErrProtectionAnchored
				}
				return tasks.Task{}, false, storage.ErrConditionFailed
			default:
				barrierErr := s.gate.SetRecoveryBarrier(ctx, "blob_owner_unknown")
				return tasks.Task{}, false, errors.Join(ErrRecoveryBarrier, barrierErr)
			}
		}
		if session.State != "protected" && session.State != "anchoring" {
			return tasks.Task{}, false, ErrProtectionAnchored
		}
		if err := s.gate.AddProtectionOwner(ctx, session.ID, intent.ID); err != nil {
			return tasks.Task{}, false, err
		}
		protected = true
	}
	var task tasks.Task
	var created bool
	if protected {
		task, created, err = s.tasks.EnqueueBlobProtected(ctx, intent, session.ScopeID, session.ReservedBytes)
	} else {
		task, created, err = s.tasks.EnqueueBlob(ctx, intent)
	}
	if err != nil {
		return tasks.Task{}, false, err
	}
	if protected {
		if err := s.tasks.ReconcileProtectionState(ctx, task.ID, session.ScopeID, []string{session.ID}, session.ReservedBytes, session.ReservedBytes); err != nil {
			return task, created, err
		}
		task, err = s.tasks.Get(ctx, task.ID)
		if err == nil {
			err = s.wakeCoveredBlob(ctx, task)
		}
		if err != nil {
			return task, created, err
		}
	}
	// A cache commit can race a blob worker that already yielded on a cache miss.
	if task.Status == tasks.WaitingCache && task.WaitReason == "cache_entry_unavailable" {
		task, err = s.tasks.Wake(ctx, task.ID)
		if err != nil {
			return task, created, err
		}
	}
	return task, created, nil
}

func validateExistingBlobTask(task tasks.Task, intent tasks.BlobIntent) error {
	if task.Kind != tasks.BlobKind || task.Authority != intent.Identity.Authority || task.Repository != intent.Identity.Repository ||
		task.BlobDigest != intent.Identity.Digest || task.BlobSize != intent.ActualSize || task.CacheVersion != intent.CacheVersion {
		return errors.New("existing blob task conflicts with its intent")
	}
	return nil
}
