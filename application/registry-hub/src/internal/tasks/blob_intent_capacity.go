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
	var record BlobIntent
	if len(data) > 1<<20 || json.Unmarshal(data, &record) != nil || record.SchemaVersion != solidificationRecordSchema || !validID(record.ID) || key != blobIntentKey(record.ID) || !strings.HasPrefix(key, blobIntentPrefix) || !validBlobIntentState(record.State) || validateBlobIdentity(record.Identity) != nil || record.Round == 0 {
		return false, storage.ErrCorruptObject
	}
	return blobIntentConsumesCapacity(record.State), nil
}
