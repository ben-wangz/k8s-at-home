package tasks

import (
	"context"
	"errors"
	"registry-hub/internal/storage"
	"time"
)

// ReconcileBlobIntentReady never follows a replacement published for the same identity.
func (r *Records) ReconcileBlobIntentReady(ctx context.Context, intent BlobIntent, mediaType, dataVersion string, size int64) (BlobIntent, bool, error) {
	if mediaType == "" || dataVersion == "" || size < 0 {
		return BlobIntent{}, false, errors.New("verified cache identity is invalid")
	}
	if intent.State != IntentWaitingCache && intent.State != IntentWaitingQuota {
		return BlobIntent{}, false, nil
	}
	current, err := r.GetBlobIntentByIdentity(ctx, intent.Identity)
	if errors.Is(err, storage.ErrNotFound) {
		return BlobIntent{}, false, nil
	}
	if err != nil {
		return BlobIntent{}, false, err
	}
	if current.ID != intent.ID || current.version != intent.version || current.CancelRequested ||
		(!current.ExpiresAt.IsZero() && !current.ExpiresAt.After(time.Now().UTC())) {
		return BlobIntent{}, false, nil
	}
	r.markBlobIntentReady(&current, mediaType, dataVersion, size)
	if err := r.SaveBlobIntent(ctx, &current); errors.Is(err, storage.ErrConditionFailed) || errors.Is(err, storage.ErrNotFound) {
		return BlobIntent{}, false, nil
	} else if err != nil {
		return BlobIntent{}, false, err
	}
	return current, true, nil
}

func (r *Records) markBlobIntentReady(intent *BlobIntent, mediaType, dataVersion string, size int64) {
	intent.CacheVersion = dataVersion
	intent.ActualSize = size
	intent.MediaType = mediaType
	intent.State = IntentReady
	intent.WakeAcknowledged = false
	intent.LastProgressAt = time.Now().UTC()
	intent.ExpiresAt = r.idleExpiry(intent.LastProgressAt)
}
