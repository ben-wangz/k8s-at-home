package diagnostics

import (
	"context"
	"registry-hub/internal/storage"
	"slices"
)

type EventArchiveRewrite struct {
	Batches int64
	Bytes   int64
}

func RewriteEventArchiveGeneration(ctx, releaseCtx context.Context, store storage.Store, source storage.Entry, ids []string, maxBytes int) (EventArchiveRewrite, error) {
	date, valid := EventArchiveGenerationDate(source.Key)
	if !valid || source.Version == "" || len(ids) == 0 || maxBytes < BatchMaxBytes+1024 || maxBytes > EventArchiveMaxBytes {
		return EventArchiveRewrite{}, storage.ErrCorruptObject
	}
	var result EventArchiveRewrite
	err := withEventDayLease(ctx, releaseCtx, store, date, func(locked context.Context) error {
		var err error
		result, err = rewriteEventArchiveGenerationLocked(locked, store, date, source, ids, maxBytes)
		return err
	})
	return result, err
}

func rewriteEventArchiveGenerationLocked(ctx context.Context, store storage.Store, date string, source storage.Entry, ids []string, maxBytes int) (EventArchiveRewrite, error) {
	manifest, version, err := ReadEventArchiveManifest(ctx, store, date)
	if err != nil {
		return EventArchiveRewrite{}, err
	}
	selected := make(map[string]struct{}, len(ids))
	var result EventArchiveRewrite
	active := 0
	for _, id := range ids {
		location, ok := manifest.Batches[id]
		if !ok || !location.Deleted && location.ArchiveKey != source.Key {
			return EventArchiveRewrite{}, storage.ErrConditionFailed
		}
		if _, duplicate := selected[id]; duplicate {
			return EventArchiveRewrite{}, storage.ErrCorruptObject
		}
		selected[id] = struct{}{}
		result.Batches++
		result.Bytes += location.SourceSize
		if !location.Deleted {
			active++
		}
	}
	if active == 0 {
		return result, nil
	}
	archive, items, err := ReadEventArchiveGeneration(ctx, store, manifest, source.Key)
	if err != nil {
		return EventArchiveRewrite{}, err
	}
	if archive.Version != source.Version {
		return EventArchiveRewrite{}, storage.ErrConditionFailed
	}
	kept := make([]EventArchiveBatch, 0, len(items))
	for _, item := range items {
		id := item.Batch.ID
		if _, remove := selected[id]; !remove {
			kept = append(kept, item)
			continue
		}
		location := manifest.Batches[id]
		location.ArchiveKey, location.ArchiveSHA256, location.ContentSHA256 = "", "", ""
		location.ArchiveIndex, location.Deleted = 0, true
		manifest.Batches[id] = location
	}
	manifest.Archives = slices.DeleteFunc(manifest.Archives, func(object EventArchiveObject) bool { return object.Key == source.Key })
	pending, _, err := planEventArchivePublication(&manifest, kept, maxBytes, false)
	if err != nil {
		return EventArchiveRewrite{}, err
	}
	if err := writePreparedEventArchives(ctx, store, &manifest, pending); err != nil {
		return EventArchiveRewrite{}, err
	}
	if _, err := PutEventArchiveManifest(ctx, store, manifest, version); err != nil {
		return EventArchiveRewrite{}, err
	}
	return result, nil
}
