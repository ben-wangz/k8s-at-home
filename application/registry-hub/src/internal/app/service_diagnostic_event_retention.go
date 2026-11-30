package app

import (
	"context"
	"errors"
	"registry-hub/internal/diagnostics"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"time"
)

func (s *Service) cleanupDiagnosticEventBatch(ctx context.Context, entry storage.Entry, p *sourceSweepCheckpoint, now time.Time) error {
	date, ok := historyCleanupEventDate(entry.Key)
	if !ok {
		return storage.ErrCorruptObject
	}
	const singleBatchRequests = 14
	if !historyCleanupRequestsAvailable(ctx, singleBatchRequests) {
		return errHistoryCleanupRequestBudget
	}
	handled, deleted, err := diagnostics.ReclaimArchivedEventBatchEntry(ctx, s.store, date, entry, now)
	if err != nil {
		return diagnosticArchiveSweepError(err)
	}
	if handled {
		if deleted {
			incrementSweepCount(p, "deleted", 1)
		} else {
			incrementSweepCount(p, "skipped", 1)
		}
		return nil
	}
	cfg := s.diagnosticsConfig()
	sealed, err := s.sealExpiredDiagnosticEventDay(ctx, entry)
	if err != nil {
		return err
	}
	if !sealed && cfg.EventCompactionEnabled {
		entries := []storage.Entry{entry}
		if offset := p.Cursor.Offset; offset >= 0 && offset < len(p.Cursor.Entries) && p.Cursor.Entries[offset].Key == entry.Key {
			entries = p.Cursor.Entries[offset:]
		}
		// Allow three source reads and, for a separate archive, two lease checks, a write, and readback.
		const requestsPerBatch = 7
		if !historyCleanupRequestsAvailable(ctx, singleBatchRequests+requestsPerBatch*min(len(entries), diagnostics.EventArchiveBatchesPerCommit)) {
			return errHistoryCleanupRequestBudget
		}
		count, err := diagnostics.CompactEventBatchPage(ctx, withHistoryCleanupCheckpointBudget(ctx), s.store, date, entries, int(cfg.EventArchiveMaxBytes), cfg.EventRetention, now)
		if err != nil {
			return diagnosticArchiveSweepError(err)
		}
		if count > 0 {
			incrementSweepCount(p, "compacted_batches", int64(count))
			return nil
		}
	}
	if !sealed || entry.ModTime == 0 || now.Sub(time.Unix(0, entry.ModTime)) < cfg.EventRetention {
		incrementSweepCount(p, "skipped", 1)
		return nil
	}
	if err := s.deleteDiagnosticObservation(ctx, entry); err != nil {
		return err
	}
	incrementSweepCount(p, "deleted", 1)
	return nil
}

func diagnosticArchiveSweepError(err error) error {
	if !errors.Is(err, errHistoryCleanupRequestBudget) && (errors.Is(err, lease.ErrHeld) || errors.Is(err, storage.ErrConditionFailed)) {
		return nil
	}
	return err
}

func (s *Service) cleanupDiagnosticEventArchive(ctx context.Context, entry storage.Entry, p *sourceSweepCheckpoint) error {
	if !historyCleanupRequestsAvailable(ctx, 20) {
		return errHistoryCleanupRequestBudget
	}
	date, isManifest := diagnostics.EventArchiveDateManifestKey(entry.Key)
	if isManifest {
		expired, err := diagnostics.ExpireEventArchiveDate(ctx, s.store, date, s.diagnosticsConfig().EventRetention, time.Now().UTC())
		if err != nil {
			return diagnosticArchiveSweepError(err)
		}
		if expired {
			incrementSweepCount(p, "deleted", 1)
		} else {
			incrementSweepCount(p, "skipped", 1)
		}
		return nil
	}
	if _, valid := diagnostics.EventArchiveDate(entry.Key); !valid {
		incrementSweepCount(p, "skipped", 1)
		return nil
	}
	deleted, err := diagnostics.ReclaimOrphanEventArchive(ctx, s.store, entry, time.Now().UTC())
	if err != nil {
		return diagnosticArchiveSweepError(err)
	}
	if deleted {
		incrementSweepCount(p, "deleted", 1)
	} else {
		incrementSweepCount(p, "skipped", 1)
	}
	return nil
}
