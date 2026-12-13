package tasks

import (
	"encoding/json"
	"registry-hub/internal/storage"
	"strings"
)

const blobIntentPrefix = "solidification/blobs/intents/"

func (r *Records) blobIntentCapacity(delta int) *storage.RecordCapacityChange {
	return &storage.RecordCapacityChange{Name: "blob-intents-v1", Prefix: blobIntentPrefix, Limit: r.maxBlobIntents, Delta: delta, Member: blobIntentCapacityMember}
}

func blobIntentCapacityMember(key string, data []byte) (bool, error) {
	var record struct {
		SchemaVersion int             `json:"schemaVersion"`
		ID            string          `json:"id"`
		State         BlobIntentState `json:"state"`
	}
	if len(data) > 1<<20 || json.Unmarshal(data, &record) != nil || record.SchemaVersion != solidificationRecordSchema || !validID(record.ID) || key != blobIntentKey(record.ID) || !strings.HasPrefix(key, blobIntentPrefix) || !validBlobIntentState(record.State) {
		return false, storage.ErrCorruptObject
	}
	return blobIntentConsumesCapacity(record.State), nil
}
