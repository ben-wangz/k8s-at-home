package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"registry-hub/internal/inventory"
	"registry-hub/internal/storage"
	"registry-hub/internal/tasks"
	"registry-hub/internal/workqueue"
	"strconv"
	"time"
)

type blobNotification struct {
	IntentID       string                `json:"intentID"`
	Identity       tasks.BlobIdentity    `json:"identity"`
	State          tasks.BlobIntentState `json:"state"`
	Generation     uint64                `json:"generation"`
	CacheVersion   string                `json:"cacheVersion"`
	DemandRevision uint64                `json:"demandRevision"`
	ExcludedRootID string                `json:"excludedRootID"`
}

type notificationProgress struct {
	Phase            int              `json:"phase"`
	Cursor           inventory.Cursor `json:"cursor"`
	WaitingWorkID    string           `json:"waitingWorkID,omitempty"`
	ConfirmedTargets uint64           `json:"confirmedTargets"`
}

func (s *Service) deferBlobNotification(ctx context.Context, intentID, excluded string) error {
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	intent, err := s.records.GetBlobIntent(bounded, intentID)
	if err != nil {
		return err
	}
	source := blobNotification{IntentID: intent.ID, Identity: intent.Identity, State: intent.State, Generation: intent.Generation, CacheVersion: intent.CacheVersion, DemandRevision: intent.DemandRevision, ExcludedRootID: excluded}
	key := notificationSource(intent, excluded)
	job, err := s.backgroundQueue().Enqueue(bounded, "notify", key, source, intent.UpdatedAt)
	if err == nil {
		if indexErr := s.indexNotificationJob(bounded, job); indexErr != nil {
			s.backgroundEvent("notify", "association_deferred", indexErr)
		}
	}
	return err
}

func notificationSource(intent tasks.BlobIntent, excluded string) string {
	return inventory.ID("notify", intent.ID, string(intent.State), intent.CacheVersion, strconv.FormatUint(intent.DemandRevision, 10), excluded)
}

func (s *Service) notificationStep(ctx context.Context, job *workqueue.Job) (any, bool, error) {
	return s.advanceNotification(ctx, job, 1)
}

func (s *Service) notificationBatch(ctx context.Context, job *workqueue.Job) (any, bool, error) {
	return s.advanceNotification(ctx, job, 16)
}

func (s *Service) advanceNotification(ctx context.Context, job *workqueue.Job, steps int) (any, bool, error) {
	deadline := time.Now().Add(200 * time.Millisecond)
	var source blobNotification
	var p notificationProgress
	if json.Unmarshal(job.Payload, &source) != nil || len(job.Progress) > 0 && json.Unmarshal(job.Progress, &p) != nil || p.Phase < 0 || p.Phase > 4 {
		return p, false, storage.ErrCorruptObject
	}
	current, err := s.records.GetBlobIntent(ctx, source.IntentID)
	if errors.Is(err, storage.ErrNotFound) {
		job.Superseded = true
		return p, true, nil
	}
	if err != nil {
		return p, false, err
	}
	if !notificationMatches(source, current) || current.Identity != source.Identity {
		job.Superseded = true
		return p, true, nil
	}
	for i := 0; i < steps && (i == 0 || time.Now().Before(deadline)); i++ {
		if err := ctx.Err(); err != nil {
			return p, false, err
		}
		done, err := s.advanceNotificationCursor(ctx, job, &p, source, &current)
		if done || err != nil {
			return p, done, err
		}
	}
	return p, false, nil
}

func (s *Service) advanceNotificationCursor(ctx context.Context, job *workqueue.Job, p *notificationProgress, source blobNotification, current *tasks.BlobIntent) (bool, error) {
	if p.Phase == 4 {
		if current.WakeAcknowledged {
			return true, nil
		}
		if err := (workqueue.Queue{Store: s.store}).Validate(ctx, *job); err != nil {
			return false, err
		}
		current.WakeAcknowledged = true
		err := s.records.SaveBlobIntent(ctx, current)
		return err == nil, err
	}
	prefix := "solidification/blobs/owners/" + source.IntentID + "/"
	if p.Phase%2 == 1 {
		data, _ := json.Marshal(source.Identity.Digest)
		hash := sha256.Sum256(data)
		prefix = "solidification/cache-protection/digests/" + hex.EncodeToString(hash[:]) + "/"
	}
	entry, ok, err := p.Cursor.Peek(ctx, s.store, prefix, 32)
	if err != nil {
		return false, err
	}
	if ok {
		rootID, err := s.notificationRoot(ctx, entry.Key, source, p.Phase%2)
		if errors.Is(err, storage.ErrNotFound) {
			rootID, err = "", nil
		}
		if err != nil {
			return false, err
		}
		if rootID != "" && rootID != source.ExcludedRootID {
			if err := s.markRootDependencyChanged(ctx, rootID, *current); err != nil {
				return false, err
			}
			if err := s.notificationChild(ctx, job, p, rootID); err != nil {
				return false, err
			}
		}
		p.Cursor.Advance()
	}
	if p.Cursor.Done {
		p.Cursor = inventory.Cursor{}
		p.Phase++
	}
	return false, nil
}

func (s *Service) notificationRoot(ctx context.Context, key string, source blobNotification, phase int) (string, error) {
	if phase == 0 {
		demand, _, err := inventory.Read[tasks.BlobDemand](ctx, s.store, key)
		return demand.RootTaskID, err
	}
	reference, _, err := inventory.Read[tasks.CacheProtectionReference](ctx, s.store, key)
	if err != nil {
		return "", err
	}
	if reference.Authority != source.Identity.Authority || reference.Repository != source.Identity.Repository {
		return "", nil
	}
	return reference.TaskID, nil
}

func (s *Service) wakeRootStep(ctx context.Context, job *workqueue.Job) (any, bool, error) {
	var root string
	if json.Unmarshal(job.Payload, &root) != nil {
		return nil, false, storage.ErrCorruptObject
	}
	err := s.wakeBlobDemandRoot(ctx, root)
	return nil, err == nil, err
}
