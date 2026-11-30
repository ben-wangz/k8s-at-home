package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
)

func TestDiagnosticRetentionReclaimsOnlyOldProbeKeysAndValidDateWriterLeases(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	oldProbe, err := f.service.store.Put(ctx, "system/probes/0123456789abcdef0123456789abcdef", strings.NewReader("probe"), 5, storage.PutOptions{IfAbsent: true})
	if err != nil {
		t.Fatal(err)
	}
	oldProbe.ModTime = time.Now().Add(-storageProbeOrphanGrace - time.Second).UnixNano()
	var progress sourceSweepCheckpoint
	if err := f.service.cleanupDiagnosticProbe(ctx, oldProbe, &progress); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.store.Head(ctx, oldProbe.Key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("old probe remained: %v", err)
	}
	activeProbe, err := f.service.store.Put(ctx, "system/probes/abcdef0123456789abcdef0123456789", strings.NewReader("probe"), 5, storage.PutOptions{IfAbsent: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.cleanupDiagnosticProbe(ctx, activeProbe, &progress); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.store.Head(ctx, activeProbe.Key); err != nil {
		t.Fatalf("recently written probe was reclaimed: %v", err)
	}

	manager := lease.NewManager(f.service.store)
	key := "leases/diagnostics/event-batch-writer/20261127"
	holder, err := manager.Acquire(ctx, strings.TrimPrefix(key, "leases/"), "writer", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := f.service.store.Head(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.cleanupDiagnosticRetentionEntry(ctx, entry, &progress); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.store.Head(ctx, key); err != nil {
		t.Fatalf("active date writer lease was deleted: %v", err)
	}
	if err := manager.Release(ctx, holder); err != nil {
		t.Fatal(err)
	}
	entry, err = f.service.store.Head(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.cleanupDiagnosticRetentionEntry(ctx, entry, &progress); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.store.Head(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("released date writer lease remains: %v", err)
	}
	invalid := "leases/diagnostics/event-batch-writer/not-a-date"
	entry, err = f.service.store.Put(ctx, invalid, strings.NewReader("{}"), 2, storage.PutOptions{IfAbsent: true})
	if err != nil {
		t.Fatal(err)
	}
	entry.ModTime = time.Now().Add(-time.Hour).UnixNano()
	if err := f.service.cleanupDiagnosticRetentionEntry(ctx, entry, &progress); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.store.Head(ctx, invalid); err != nil {
		t.Fatalf("invalid key under lease prefix was deleted: %v", err)
	}
}

func TestStorageProbeCleanupRequiresValidOldKey(t *testing.T) {
	f := newStagedAcceptanceFixture(t, 1<<20)
	ctx := context.Background()
	entry, err := f.service.store.Put(ctx, "system/probes/0123456789abcdef0123456789abcdef", strings.NewReader("probe"), 5, storage.PutOptions{IfAbsent: true})
	if err != nil {
		t.Fatal(err)
	}
	entry.ModTime = time.Now().Add(-storageProbeOrphanGrace - time.Second).UnixNano()
	var progress sourceSweepCheckpoint
	if err := f.service.cleanupDiagnosticRetentionEntry(ctx, entry, &progress); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.store.Head(ctx, entry.Key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("probe retained beyond orphan grace: %v", err)
	}
}

func TestStorageProbeCleanupPreservesReplacementWithSameSizeAndModTime(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := filesystem.New(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f := newStagedAcceptanceFixtureWithStore(t, 1<<20, store)
	const key = "system/probes/0123456789abcdef0123456789abcdef"
	original, err := store.Put(ctx, key, strings.NewReader("before"), 6, storage.PutOptions{IfAbsent: true})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-2 * storageProbeOrphanGrace).Truncate(time.Second)
	path := filepath.Join(root, key)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	entries, _, err := storage.Scan(ctx, f.service.store, "system/probes/", "", 1)
	if err != nil || len(entries) != 1 || entries[0].Version != "" || entries[0].MetadataFingerprint == "" {
		t.Fatalf("metadata-only listing = %+v, %v", entries, err)
	}
	if _, err := store.Put(ctx, key, strings.NewReader("after!"), 6, storage.PutOptions{IfMatch: original.Version}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	current, err := store.Head(ctx, key)
	listed := entries[0]
	if err != nil || current.Size != listed.Size || current.ModTime != listed.ModTime || current.MetadataFingerprint == listed.MetadataFingerprint {
		t.Fatalf("replacement metadata = %+v, listed = %+v, %v", current, listed, err)
	}
	var progress sourceSweepCheckpoint
	if err := f.service.cleanupDiagnosticProbe(ctx, listed, &progress); err != nil || progress.Status.Counts["skipped"] != 1 {
		t.Fatalf("stale cleanup result = %+v, %v", progress.Status.Counts, err)
	}
	if err := f.service.deleteDiagnosticObservation(ctx, listed); !errors.Is(err, storage.ErrConditionFailed) {
		t.Fatalf("stale diagnostic observation cleanup = %v", err)
	}
	if head, err := store.Head(ctx, key); err != nil || head.Version != current.Version {
		t.Fatalf("replacement changed after stale cleanup: %+v, %v", head, err)
	}
	if err := f.service.cleanupDiagnosticProbe(ctx, current, &progress); err != nil || progress.Status.Counts["deleted"] != 1 {
		t.Fatalf("cleanup with fresh metadata = %+v, %v", progress.Status.Counts, err)
	}
}

func TestStorageProbeSweepResumesAcrossPagesAndProtectsActiveProbe(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	base, err := filesystem.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	f := newStagedAcceptanceFixtureWithStore(t, 1<<20, base)
	const prefix = "system/probes/"
	const kind = "diagnostic_retention_storage_probes"
	old := time.Now().Add(-storageProbeOrphanGrace - time.Minute)
	for i := range 35 {
		key := fmt.Sprintf("%s%032x", prefix, i)
		if _, err := base.Put(ctx, key, strings.NewReader("probe"), 5, storage.PutOptions{IfAbsent: true}); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(root, key), old, old); err != nil {
			t.Fatal(err)
		}
	}
	freshKey := prefix + strings.Repeat("f", 32)
	if _, err := base.Put(ctx, freshKey, strings.NewReader("probe"), 5, storage.PutOptions{IfAbsent: true}); err != nil {
		t.Fatal(err)
	}
	step := func(ctx context.Context, entry storage.Entry, checkpoint *sourceSweepCheckpoint) error {
		return f.service.cleanupDiagnosticRetentionEntry(ctx, entry, checkpoint)
	}
	var checkpoint sourceSweepCheckpoint
	for range 10 {
		f.service.sourceSweepBatch(ctx, kind, prefix, &checkpoint, step)
		if checkpoint.Cursor.Done {
			break
		}
		data, err := json.Marshal(checkpoint)
		if err != nil {
			t.Fatal(err)
		}
		checkpoint = sourceSweepCheckpoint{}
		if err := json.Unmarshal(data, &checkpoint); err != nil {
			t.Fatal(err)
		}
	}
	entries, next, err := storage.Scan(ctx, base, prefix, "", 32)
	if err != nil || !checkpoint.Cursor.Done || next != "" || len(entries) != 1 || entries[0].Key != freshKey {
		t.Fatalf("resumed probe sweep retained wrong entries: done=%t count=%d error=%v", checkpoint.Cursor.Done, len(entries), err)
	}
}
