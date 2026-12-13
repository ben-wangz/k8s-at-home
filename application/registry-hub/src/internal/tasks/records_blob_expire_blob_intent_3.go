package tasks

import (
	"context"
	"errors"
	"registry-hub/internal/storage"
	"strings"
	"time"
)

// ExpireBlobIntent retires the exact revision whose task and protection were checked.
func (r *Records) ExpireBlobIntent(ctx context.Context, intent BlobIntent, cutoff time.Time) (BlobIntent, bool, error) {
	switch intent.State {
	case IntentWaitingCache, IntentWaitingQuota, IntentReady, IntentRetryWait:
	default:
		return intent, false, nil
	}
	if intent.ExpiresAt.IsZero() || intent.ExpiresAt.After(cutoff) {
		return intent, false, nil
	}
	intent.State = IntentCancelled
	intent.WakeAcknowledged = false
	intent.ProtectionSessionID = ""
	intent.ErrorClass = "idle_expired"
	intent.ErrorMessage = "solidification intent expired without progress"
	err := r.SaveBlobIntent(ctx, &intent)
	switch {
	case err == nil:
		return intent, true, nil
	case errors.Is(err, storage.ErrConditionFailed), errors.Is(err, storage.ErrNotFound):
		return BlobIntent{}, false, nil
	case errors.Is(err, storage.ErrUnknownCommit):
		latest, readErr := r.GetBlobIntent(ctx, intent.ID)
		if readErr == nil && sameBlobIntentIdentity(latest, intent.Identity, intent.Round, intent.Generation) && latest.State == IntentCancelled && latest.ErrorClass == "idle_expired" {
			return latest, true, nil
		}
		return BlobIntent{}, false, errors.Join(err, readErr)
	default:
		return BlobIntent{}, false, err
	}
}

func (r *Records) SetBlobIntentProtectionSession(ctx context.Context, id, sessionID string) error {
	if sessionID != "" && !validID(sessionID) {
		return errors.New("blob protection session ID is invalid")
	}
	for attempt := 0; attempt < 16; attempt++ {
		intent, err := r.GetBlobIntent(ctx, id)
		if err != nil {
			return err
		}
		if intent.ProtectionSessionID == sessionID {
			return nil
		}
		intent.ProtectionSessionID = sessionID
		if err := r.SaveBlobIntent(ctx, &intent); errors.Is(err, storage.ErrConditionFailed) || errors.Is(err, storage.ErrUnknownCommit) {
			continue
		} else {
			return err
		}
	}
	return storage.ErrUnavailable
}

func (r *Records) ClearBlobIntentProtectionSession(ctx context.Context, id, expectedSessionID string) error {
	if !validID(expectedSessionID) {
		return errors.New("blob protection session ID is invalid")
	}
	for attempt := 0; attempt < 16; attempt++ {
		intent, err := r.GetBlobIntent(ctx, id)
		if err != nil {
			return err
		}
		if intent.ProtectionSessionID != expectedSessionID {
			return nil
		}
		intent.ProtectionSessionID = ""
		if err := r.SaveBlobIntent(ctx, &intent); errors.Is(err, storage.ErrConditionFailed) || errors.Is(err, storage.ErrUnknownCommit) {
			continue
		} else {
			return err
		}
	}
	return storage.ErrUnavailable
}

func (r *Records) ListBlobIntents(ctx context.Context, token string, limit int) ([]BlobIntent, string, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	entries, next, err := r.store.List(ctx, "solidification/blobs/intents/", token, limit)
	if err != nil {
		return nil, "", err
	}
	intents := make([]BlobIntent, 0, len(entries))
	for _, entry := range entries {
		id := strings.TrimSuffix(strings.TrimPrefix(entry.Key, "solidification/blobs/intents/"), ".json")
		intent, getErr := r.GetBlobIntent(ctx, id)
		if errors.Is(getErr, storage.ErrNotFound) {
			continue
		}
		if getErr != nil {
			return nil, "", getErr
		}
		intents = append(intents, intent)
	}
	return intents, next, nil
}

func (r *Records) RebuildRootBlobDemandIndexes(ctx context.Context) error {
	intentToken := ""
	for {
		intents, nextIntent, err := r.ListBlobIntents(ctx, intentToken, 500)
		if err != nil {
			return err
		}
		for _, intent := range intents {
			demandToken := ""
			for {
				demands, nextDemand, err := r.ListBlobDemandRecords(ctx, intent.ID, demandToken, 500)
				if err != nil {
					return err
				}
				for _, demand := range demands {
					if err := r.saveRootBlobDemandIndex(ctx, demand); err != nil {
						return err
					}
				}
				if nextDemand == "" {
					break
				}
				demandToken = nextDemand
			}
		}
		if nextIntent == "" {
			return nil
		}
		intentToken = nextIntent
	}
}
