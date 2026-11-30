package diagnostics

import (
	"context"
	"errors"
	"sort"
	"strings"

	"registry-hub/internal/storage"
)

type EventBatchIterator struct {
	store     storage.Store
	date      string
	afterID   string
	includeID bool
	dates     EventBatchDateRange
	day       *eventBatchDay
}

// EventBatchDateRange limits iteration to inclusive UTC dates.
type EventBatchDateRange struct {
	From    string
	Through string
}

func NewEventBatchIterator(store storage.Store, date, id string, includeID bool, dates EventBatchDateRange) *EventBatchIterator {
	if date < dates.From {
		date, id, includeID = "", "", false
	}
	return &EventBatchIterator{store: store, date: date, afterID: id, includeID: includeID, dates: dates}
}

func (it *EventBatchIterator) Next(ctx context.Context) (EventBatchReference, error) {
	if it.dates.Through != "" && it.dates.From > it.dates.Through {
		return EventBatchReference{}, nil
	}
	if it.date == "" {
		date, err := nextEventBatchDate(ctx, it.store, it.dates.From, "")
		if err != nil || date == "" {
			return EventBatchReference{}, err
		}
		it.date = date
	}
	for {
		if it.dates.Through != "" && it.date > it.dates.Through {
			return EventBatchReference{}, nil
		}
		if it.day == nil {
			day, err := openEventBatchDay(ctx, it.store, it.date, it.afterID, it.includeID)
			if err != nil {
				return EventBatchReference{}, err
			}
			it.day = day
		}
		ref, err := it.day.next(ctx, it.store)
		if err != nil || ref.BatchID != "" {
			return ref, err
		}
		if it.date == it.dates.Through {
			return EventBatchReference{}, nil
		}
		date, err := nextEventBatchDate(ctx, it.store, "", it.date)
		if err != nil || date == "" {
			return EventBatchReference{}, err
		}
		it.date, it.afterID, it.includeID, it.day = date, "", false, nil
	}
}

func nextEventBatchDate(ctx context.Context, store storage.Store, from, previous string) (string, error) {
	var earliest string
	for _, prefix := range []string{BatchPrefix, EventArchivePrefix} {
		after := ""
		if from != "" {
			after = prefix + from
		}
		if previous != "" {
			// '/' sorts before '0', so this skips all children of the previous date.
			after = prefix + previous + "0"
		}
		entries, err := storage.ScanAfter(ctx, store, prefix, after, 1)
		if err != nil {
			return "", err
		}
		if len(entries) == 0 {
			continue
		}
		relative, prefixed := strings.CutPrefix(entries[0].Key, prefix)
		date, _, dated := strings.Cut(relative, "/")
		if !prefixed || !dated || !validEventDate(date) || date < from || date <= previous {
			return "", storage.ErrCorruptObject
		}
		if earliest == "" || date < earliest {
			earliest = date
		}
	}
	return earliest, nil
}

type eventBatchDay struct {
	date         string
	afterKey     string
	manifest     EventArchiveManifest
	archived     []EventBatchReference
	physical     []storage.Entry
	physicalDone bool
}

func openEventBatchDay(ctx context.Context, store storage.Store, date, afterID string, includeID bool) (*eventBatchDay, error) {
	day := &eventBatchDay{date: date}
	if afterID != "" {
		day.afterKey = EventBatchKey(date, afterID)
		if includeID {
			day.afterKey = strings.TrimSuffix(day.afterKey, ".json")
		}
	}
	manifest, _, err := ReadEventArchiveManifest(ctx, store, date)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	day.manifest = manifest
	versions := make(map[string]string, len(manifest.Archives))
	for _, archive := range manifest.Archives {
		versions[archive.Key] = archive.Version
	}
	for id, location := range manifest.Batches {
		if location.Deleted || id < afterID || id == afterID && !includeID {
			continue
		}
		day.archived = append(day.archived, EventBatchReference{
			Date: date, BatchID: id, ArchiveKey: location.ArchiveKey, ArchiveVersion: versions[location.ArchiveKey],
			ArchiveSHA256: location.ArchiveSHA256, ArchiveIndex: location.ArchiveIndex,
		})
	}
	sort.Slice(day.archived, func(i, j int) bool { return day.archived[i].BatchID < day.archived[j].BatchID })
	return day, nil
}

func (day *eventBatchDay) next(ctx context.Context, store storage.Store) (EventBatchReference, error) {
	const listSize = 32
	for {
		if len(day.physical) == 0 && !day.physicalDone {
			entries, err := storage.ScanAfter(ctx, store, BatchPrefix+day.date+"/", day.afterKey, listSize)
			if err != nil {
				return EventBatchReference{}, err
			}
			day.physical, day.physicalDone = entries, len(entries) < listSize
			if len(entries) > 0 {
				day.afterKey = entries[len(entries)-1].Key
			}
		}
		var id string
		if len(day.physical) > 0 {
			var valid bool
			id, valid = eventBatchIDFromKey(day.date, day.physical[0].Key)
			if !valid {
				return EventBatchReference{}, storage.ErrCorruptObject
			}
		}
		if len(day.archived) > 0 && (id == "" || day.archived[0].BatchID <= id) {
			ref := day.archived[0]
			day.archived = day.archived[1:]
			if ref.BatchID == id {
				day.physical = day.physical[1:]
			}
			return ref, nil
		}
		if id == "" {
			return EventBatchReference{}, nil
		}
		entry := day.physical[0]
		day.physical = day.physical[1:]
		if _, indexed := day.manifest.Batches[id]; !indexed {
			return EventBatchReference{Date: day.date, BatchID: id, PhysicalKey: entry.Key}, nil
		}
	}
}
