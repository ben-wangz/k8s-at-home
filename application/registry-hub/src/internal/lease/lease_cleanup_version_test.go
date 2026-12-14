package lease

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
)

func TestDeleteInactiveVersionPreservesLegacyUntilAuthorized(t *testing.T) {
	for _, name := range []string{"denied", "allowed", "stale observation", "concurrent takeover", "unknown schema", "missing observation", "missing storage version"} {
		t.Run(name, func(t *testing.T) { testDeleteInactiveVersionLegacy(t, name) })
	}
}

func testDeleteInactiveVersionLegacy(t *testing.T, name string) {
	t.Helper()
	ctx := t.Context()
	base, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = base.Close() })
	const key = "leases/diagnostics/event-batch-writer/20000101"
	current := record{SchemaVersion: leaseSchemaPrevious, Owner: "old", FencingToken: 7, State: "released"}
	if name == "unknown schema" {
		current.SchemaVersion = 99
	}
	data, err := json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	before, err := base.Put(ctx, key, bytes.NewReader(data), int64(len(data)), storage.PutOptions{IfAbsent: true})
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(base)
	version := before.Version
	switch name {
	case "stale observation":
		version = "stale-version"
	case "missing observation":
		version = ""
	case "missing storage version":
		manager = NewManager(leaseGetWithoutVersion{Store: base})
	}
	calls := 0
	var successor Lease
	removed, cleanupErr := manager.DeleteInactiveVersion(ctx, key, version, func(check context.Context) error {
		calls++
		if head, err := base.Head(check, key); err != nil || head.Version != before.Version {
			t.Fatalf("lease changed before guard: entry=%+v err=%v", head, err)
		}
		switch name {
		case "denied":
			return ErrLost
		case "concurrent takeover":
			var err error
			successor, err = manager.Acquire(check, "diagnostics/event-batch-writer/20000101", "new", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
		}
		return nil
	})
	if removed != (name == "allowed") {
		t.Fatalf("removed=%t err=%v", removed, cleanupErr)
	}
	after, headErr := base.Head(ctx, key)
	switch name {
	case "allowed":
		if calls != 1 || cleanupErr != nil || !errors.Is(headErr, storage.ErrNotFound) {
			t.Fatalf("authorized cleanup: calls=%d cleanup=%v HEAD=%v", calls, cleanupErr, headErr)
		}
	case "concurrent takeover":
		if calls != 1 || cleanupErr != nil || headErr != nil || after.Version == before.Version || successor.FencingToken <= current.FencingToken || manager.Validate(ctx, successor) != nil {
			t.Fatalf("concurrent lease was not protected: successor=%+v entry=%+v calls=%d cleanup=%v HEAD=%v", successor, after, calls, cleanupErr, headErr)
		}
	default:
		wantCalls := 0
		var wantErr error
		switch name {
		case "denied":
			wantCalls, wantErr = 1, ErrLost
		case "missing observation", "missing storage version":
			wantErr = storage.ErrUnavailable
		}
		correctErr := errors.Is(cleanupErr, wantErr)
		if name == "unknown schema" {
			correctErr = cleanupErr != nil
		}
		if calls != wantCalls || !correctErr || headErr != nil || after.Version != before.Version {
			t.Fatalf("cleanup modified protected state: entry=%+v calls=%d cleanup=%v HEAD=%v", after, calls, cleanupErr, headErr)
		}
	}
}

type leaseGetWithoutVersion struct{ storage.Store }

func (s leaseGetWithoutVersion) Get(ctx context.Context, key string) (storage.Object, error) {
	object, err := s.Store.Get(ctx, key)
	object.Version = ""
	return object, err
}
