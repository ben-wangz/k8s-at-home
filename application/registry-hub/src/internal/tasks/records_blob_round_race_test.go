package tasks

import (
	"context"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/filesystem"
	"strings"
	"testing"
	"time"
)

type beforeBlobIntentIndexRead struct {
	storage.Store
	run func()
}

func (s *beforeBlobIntentIndexRead) Get(ctx context.Context, key string) (storage.Object, error) {
	if s.run != nil && strings.HasPrefix(key, "solidification/blobs/index/") {
		run := s.run
		s.run = nil
		run()
	}
	return s.Store.Get(ctx, key)
}

func TestStartBlobIntentRoundUsesFreshStateAtSameID(t *testing.T) {
	ctx := context.Background()
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	writer := NewRecords(store)
	intent, _, err := writer.EnsureBlobIntent(ctx, architectIdentity(1), 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.SetBlobIntentState(ctx, intent.ID, IntentVerified, "", ""); err != nil {
		t.Fatal(err)
	}
	reader := NewRecords(&beforeBlobIntentIndexRead{Store: store, run: func() {
		if _, err := writer.SetBlobIntentState(ctx, intent.ID, IntentReady, "", ""); err != nil {
			t.Fatal(err)
		}
	}})
	reader.SetMaxBlobIntents(1)
	current, err := reader.StartBlobIntentRound(ctx, intent.ID)
	if err != nil || current.ID != intent.ID || current.State != IntentReady {
		t.Fatalf("round decision ignored the latest same-ID state: %s %s %v", current.ID, current.State, err)
	}
}

func TestExpireBlobIntentPreservesConcurrentProtectionRevision(t *testing.T) {
	ctx := context.Background()
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	records := NewRecords(store)
	expired, _, err := records.EnsureBlobIntent(ctx, architectIdentity(1), 1, "")
	if err != nil {
		t.Fatal(err)
	}
	expired.ExpiresAt = time.Now().Add(-time.Minute)
	if err := records.SaveBlobIntent(ctx, &expired); err != nil {
		t.Fatal(err)
	}
	session := strings.Repeat("a", 32)
	if err := records.SetBlobIntentProtectionSession(ctx, expired.ID, session); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := records.ExpireBlobIntent(ctx, expired, time.Now()); ok || err != nil {
		t.Fatalf("expiry overwrote a new protection revision: %t %v", ok, err)
	}
	current, err := records.GetBlobIntent(ctx, expired.ID)
	if err != nil || current.State != IntentWaitingCache || current.ProtectionSessionID != session {
		t.Fatalf("new protection revision was lost: %s %s %v", current.State, current.ProtectionSessionID, err)
	}
}
