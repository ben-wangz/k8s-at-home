package app

import (
	"context"
	"encoding/hex"
	"errors"
	"registry-hub/internal/diagnostics"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"strings"
	"time"
)

const diagnosticEventWatermarkWorker = "diagnostic_retention_event_watermark"
const storageProbeOrphanGrace = 2 * time.Minute

func (s *Service) sealExpiredDiagnosticEventDay(ctx context.Context, entry storage.Entry) (bool, error) {
	date, valid := historyCleanupEventDate(entry.Key)
	if !valid {
		return false, storage.ErrCorruptObject
	}
	if until := s.diagnosticSealBackoff.dueAt(date); until.After(time.Now()) {
		return false, diagnosticPartitionDeferred{until: until}
	}
	sealed, err := diagnostics.SealExpiredEventDay(ctx, s.store, date, s.diagnosticsConfig().EventRetention, time.Now().UTC())
	if err == nil {
		s.diagnosticSealBackoff.clear(date)
	} else if !errors.Is(ctx.Err(), context.Canceled) && !errors.Is(err, errHistoryCleanupRequestBudget) {
		s.diagnosticSealBackoff.deferRetry(date)
	}
	return sealed, err
}

func (s *Service) cleanupLegacyHistoryObservation(ctx context.Context, entry storage.Entry, p *sourceSweepCheckpoint, age time.Duration, classify func(context.Context, storage.Entry, time.Time) (historyCleanupCandidate, error)) error {
	now := time.Now().UTC()
	if entry.ModTime == 0 || now.Sub(time.Unix(0, entry.ModTime)) < age {
		incrementSweepCount(p, "skipped", 1)
		return nil
	}
	candidate, err := classify(ctx, entry, now)
	if err != nil {
		return err
	}
	if !candidate.Eligible {
		incrementSweepCount(p, "skipped", 1)
		incrementSweepCount(p, candidate.Reason, 1)
		return nil
	}
	deleted, missing, err := s.deleteHistoryEntryConditional(ctx, entry)
	if deleted {
		incrementSweepCount(p, "deleted", 1)
	} else if missing {
		incrementSweepCount(p, "missing", 1)
	}
	return err
}

func (s *Service) cleanupDiagnosticSourceLease(ctx context.Context, entry storage.Entry, p *sourceSweepCheckpoint) error {
	deleted, err := lease.NewManager(s.store).DeleteInactive(ctx, entry.Key)
	return countDiagnosticLeaseCleanup(p, deleted, err)
}

func diagnosticWriterLeaseStorageContext(ctx context.Context) context.Context {
	// A synchronous storage diagnostic could acquire this lease and invalidate the retry identity.
	return context.WithValue(ctx, diagnosticWriteKey{}, true)
}

func (s *Service) cleanupDiagnosticWriterLease(ctx context.Context, entry storage.Entry, p *sourceSweepCheckpoint) error {
	date, valid := diagnosticEventBatchWriterLeaseDate(entry.Key)
	// Archiving a sweep failure can acquire the current day's writer lease.
	if !valid || date >= time.Now().UTC().Format("20060102") {
		return countDiagnosticLeaseCleanup(p, false, nil)
	}
	storeCtx := diagnosticWriterLeaseStorageContext(ctx)
	if entry.Version == "" {
		// Filesystem metadata listings supply a fingerprint instead of a CAS version.
		if entry.MetadataFingerprint == "" {
			return countDiagnosticLeaseCleanup(p, false, nil)
		}
		current, err := s.store.Head(storeCtx, entry.Key)
		if errors.Is(err, storage.ErrNotFound) {
			return countDiagnosticLeaseCleanup(p, true, nil)
		}
		if err != nil {
			return err
		}
		if current.MetadataFingerprint != entry.MetadataFingerprint {
			return countDiagnosticLeaseCleanup(p, false, nil)
		}
		entry.Version = current.Version
	}
	deleted, err := lease.NewManager(s.store).DeleteInactiveVersion(storeCtx, entry.Key, entry.Version, inventory.ValidateWriteGuard)
	return countDiagnosticLeaseCleanup(p, deleted, err)
}

func countDiagnosticLeaseCleanup(p *sourceSweepCheckpoint, deleted bool, err error) error {
	if err != nil {
		return err
	}
	if !deleted {
		incrementSweepCount(p, "skipped", 1)
		return nil
	}
	incrementSweepCount(p, "deleted", 1)
	return nil
}

func (s *Service) cleanupDiagnosticProbe(ctx context.Context, entry storage.Entry, p *sourceSweepCheckpoint) error {
	name := strings.TrimPrefix(entry.Key, "system/probes/")
	if name == entry.Key || len(name) != 32 {
		incrementSweepCount(p, "skipped", 1)
		return nil
	}
	if _, err := hex.DecodeString(name); err != nil {
		incrementSweepCount(p, "skipped", 1)
		return nil
	}
	if entry.ModTime == 0 || time.Since(time.Unix(0, entry.ModTime)) < storageProbeOrphanGrace {
		incrementSweepCount(p, "skipped", 1)
		return nil
	}
	deleted, missing, err := s.deleteHistoryEntryConditional(ctx, entry)
	if errors.Is(err, storage.ErrConditionFailed) {
		incrementSweepCount(p, "skipped", 1)
		return nil
	}
	if err != nil {
		return err
	}
	if deleted {
		incrementSweepCount(p, "deleted", 1)
	} else if missing {
		incrementSweepCount(p, "missing", 1)
	}
	return nil
}

func (s *Service) deleteDiagnosticObservation(ctx context.Context, entry storage.Entry) error {
	if entry.Version == "" {
		current, err := s.store.Head(ctx, entry.Key)
		if err != nil {
			return err
		}
		if historyCleanupEntryChanged(entry, current) {
			return storage.ErrConditionFailed
		}
		entry = current
	}
	err := s.store.DeleteIfMatch(ctx, entry.Key, entry.Version)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if errors.Is(err, storage.ErrUnknownCommit) {
		current, headErr := s.store.Head(ctx, entry.Key)
		if errors.Is(headErr, storage.ErrNotFound) {
			return nil
		}
		if headErr != nil {
			return errors.Join(err, headErr)
		}
		if sourceEntryVersion(current) != sourceEntryVersion(entry) {
			return storage.ErrConditionFailed
		}
	}
	return err
}
