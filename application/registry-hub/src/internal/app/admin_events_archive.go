package app

import (
	"context"
	"errors"
	"net/url"
	"registry-hub/internal/diagnostics"
	"registry-hub/internal/storage"
	"time"
)

func (s *Service) appendArchivedDiagnosticBatchPage(ctx context.Context, page *eventPage, values url.Values, since, before time.Time, cursor *diagnosticCursor, limit int) error {
	dates := eventBatchQueryDates(since, before, page.HistoryBefore)
	it := diagnostics.NewEventBatchIterator(s.store, cursor.BatchDate, cursor.BatchID, cursor.BatchOffset != 0, dates)
	ref, err := it.Next(ctx)
	for err == nil && ref.BatchID != "" {
		batch, readErr := diagnostics.ReadEventBatchReference(ctx, s.store, ref.Date, ref)
		if errors.Is(readErr, storage.ErrNotFound) || errors.Is(readErr, storage.ErrCorruptObject) {
			it = diagnostics.NewEventBatchIterator(s.store, ref.Date, ref.BatchID, true, dates)
			reloaded, err := it.Next(ctx)
			if err != nil {
				return err
			}
			if reloaded.Date != ref.Date || reloaded.BatchID != ref.BatchID {
				ref = reloaded
				continue
			}
			batch, readErr = diagnostics.ReadEventBatchReference(ctx, s.store, reloaded.Date, reloaded)
		}
		if readErr != nil {
			return readErr
		}
		offset := 0
		if ref.Date == cursor.BatchDate && ref.BatchID == cursor.BatchID {
			offset = cursor.BatchOffset
		}
		if offset > len(batch.Events) {
			return storage.ErrCorruptObject
		}
		for offset < len(batch.Events) {
			event := batch.Events[offset]
			offset++
			page.Scanned++
			if diagnosticEventMatches(event, values, since, before, page.HistoryBefore) {
				page.Items = append(page.Items, event)
			}
			if len(page.Items) >= limit {
				break
			}
		}
		cursor.BatchDate, cursor.BatchID = ref.Date, ref.BatchID
		if offset < len(batch.Events) {
			cursor.BatchOffset = offset
			return nil
		}
		cursor.BatchOffset = 0
		ref, err = it.Next(ctx)
		if len(page.Items) >= limit {
			// A lookahead failure belongs to the next page.
			if err == nil && ref.BatchID == "" {
				cursor.Phase = 2
			}
			return nil
		}
	}
	if err == nil && ref.BatchID == "" {
		cursor.Phase = 2
	}
	return err
}

func eventBatchQueryDates(since, before, historyBefore time.Time) diagnostics.EventBatchDateRange {
	var dates diagnostics.EventBatchDateRange
	if since.Before(historyBefore) {
		since = historyBefore
	}
	if !since.IsZero() {
		dates.From = since.UTC().Format("20060102")
	}
	if !before.IsZero() {
		dates.Through = before.UTC().Add(-time.Nanosecond).Format("20060102")
	}
	return dates
}
