package app

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
)

func TestDiagnosticRetentionWriterLeaseCleanupWriteOutcomes(t *testing.T) {
	for _, test := range []struct {
		name       string
		fault      error
		guardErr   error
		commit     bool
		wantErr    error
		wantWrites int
	}{
		{name: "committed unknown delete", fault: storage.ErrUnknownCommit, commit: true, wantWrites: 1},
		{name: "uncommitted unknown delete", fault: storage.ErrUnknownCommit, wantErr: storage.ErrUnknownCommit, wantWrites: 1},
		{name: "storage rejects delete", fault: storage.ErrPermissionDenied, wantErr: storage.ErrPermissionDenied, wantWrites: 1},
		{name: "worker guard rejects delete", guardErr: lease.ErrLost, wantErr: lease.ErrLost},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, fault, entry := releasedDiagnosticWriterLease(t)
			fault.deleteErr, fault.commitDelete = test.fault, test.commit
			ctx := inventory.WithWriteGuard(t.Context(), func(context.Context) error { return test.guardErr })
			var progress sourceSweepCheckpoint
			err := s.cleanupDiagnosticRetentionEntry(ctx, entry, &progress)
			if !errors.Is(err, test.wantErr) || fault.deletes != test.wantWrites {
				t.Fatalf("cleanup writes=%d err=%v, want %d and %v", fault.deletes, err, test.wantWrites, test.wantErr)
			}
			current, err := s.store.Head(t.Context(), entry.Key)
			if test.commit {
				if !errors.Is(err, storage.ErrNotFound) || progress.Status.Counts["deleted"] != 1 {
					t.Fatalf("committed delete not confirmed: counts=%v err=%v", progress.Status.Counts, err)
				}
			} else if err != nil || current.Version != entry.Version || progress.Status.Counts["deleted"] != 0 {
				t.Fatalf("failed delete changed lease: old=%+v current=%+v counts=%v err=%v", entry, current, progress.Status.Counts, err)
			}
		})
	}
}

func TestDiagnosticRetentionWriterLeaseCleanupRejectsUnverifiedObservation(t *testing.T) {
	s, fault, before := releasedDiagnosticWriterLease(t)
	for _, entry := range []storage.Entry{
		{Key: before.Key, ModTime: before.ModTime, Size: before.Size},
		{Key: before.Key, MetadataFingerprint: "stale-list-fingerprint"},
	} {
		var progress sourceSweepCheckpoint
		if err := s.cleanupDiagnosticRetentionEntry(t.Context(), entry, &progress); err != nil || fault.deletes != 0 || progress.Status.Counts["skipped"] != 1 {
			t.Fatalf("unverified observation ran cleanup: entry=%+v writes=%d counts=%v err=%v", entry, fault.deletes, progress.Status.Counts, err)
		}
	}
}

func releasedDiagnosticWriterLease(t *testing.T) (*Service, *diagnosticRetentionLeaseDeleteStore, storage.Entry) {
	t.Helper()
	return newReleasedWriterLease(t, newFilesystemStore(t), time.Now().UTC().AddDate(0, 0, -1))
}

func newReleasedWriterLease(t *testing.T, base storage.Store, at time.Time) (*Service, *diagnosticRetentionLeaseDeleteStore, storage.Entry) {
	t.Helper()
	ctx := t.Context()
	name := diagnosticPartitionLeaseKey(at.UTC().Format("20060102"))
	fault := &diagnosticRetentionLeaseDeleteStore{Store: base, key: "leases/" + name}
	s := newDiagnosticWriterLeaseRetentionService(ctx, fault, &bytes.Buffer{}, "cleanup")
	holder := releaseDiagnosticWriter(t, lease.NewManager(s.store), at)
	entry, err := s.store.Head(ctx, holder.Key)
	if err != nil {
		t.Fatal(err)
	}
	return s, fault, entry
}

func releaseDiagnosticWriter(t *testing.T, manager *lease.Manager, at time.Time) lease.Lease {
	t.Helper()
	ctx := t.Context()
	holder, err := manager.Acquire(ctx, diagnosticPartitionLeaseKey(at.UTC().Format("20060102")), "writer", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Release(ctx, holder); err != nil {
		t.Fatal(err)
	}
	return holder
}
