package workqueue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"registry-hub/internal/storage"
)

// Lookup verifies the payload and identity, including after receipt compaction.
func (q Queue) Lookup(ctx context.Context, kind, source string, payload any) (Job, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return Job{}, err
	}
	id := ID(kind, source)
	job, err := q.Read(ctx, kind, id)
	if err == nil {
		if !bytes.Equal(job.Payload, data) {
			return Job{}, storage.ErrCorruptObject
		}
		return job, nil
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return Job{}, err
	}
	if completed, found, markerErr := q.completionMarker(ctx, kind, id, data); found || markerErr != nil {
		return completed, markerErr
	}
	return Job{}, storage.ErrNotFound
}
