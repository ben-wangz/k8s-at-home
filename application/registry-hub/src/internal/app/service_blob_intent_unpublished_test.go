package app

import (
	"context"
	"errors"
	"io"
	"registry-hub/internal/artifact"
	"registry-hub/internal/storage"
	"registry-hub/internal/tasks"
	"strings"
	"testing"
	"time"
)

type lostBlobIntentPublication struct {
	storage.Store
	dropPublication bool
}

func (s *lostBlobIntentPublication) Put(ctx context.Context, key string, body io.Reader, size int64, options storage.PutOptions) (storage.Entry, error) {
	if s.dropPublication && strings.HasPrefix(key, "solidification/blobs/index/") {
		return storage.Entry{}, storage.ErrUnknownCommit
	}
	return s.Store.Put(ctx, key, body, size, options)
}

func TestReconcileBlobIntentExpiresUnpublishedReservationWithCache(t *testing.T) {
	for _, sameIdentity := range []bool{false, true} {
		name := "single-slot"
		if sameIdentity {
			name = "published-replacement"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, _, _ := newTerminalDemandFixture(t)
			s.cache = artifact.NewCache(s.store)
			identity := tasks.BlobIdentity{Authority: "ghcr.io", Repository: "team/image"}
			digest, err := s.cache.PutBytes(ctx, identity.Authority, identity.Repository, "application/octet-stream", []byte("cached blob"))
			if err != nil {
				t.Fatal(err)
			}
			identity.Digest = digest
			fault := &lostBlobIntentPublication{Store: s.store, dropPublication: true}
			s.records = tasks.NewRecords(fault)
			s.records.SetMaxBlobIntents(1)
			if _, _, err := s.records.EnsureBlobIntent(ctx, identity, 1, ""); !errors.Is(err, storage.ErrRecordCapacity) {
				t.Fatalf("ambiguous publication should leave one reservation: %v", err)
			}
			intents, _, err := s.records.ListBlobIntents(ctx, "", 10)
			if err != nil || len(intents) != 1 {
				t.Fatalf("expected one unpublished intent, got %d: %v", len(intents), err)
			}
			orphan := intents[0]
			fault.dropPublication = false
			newIdentity := identity
			if sameIdentity {
				s.records.SetMaxBlobIntents(2)
				published, _, err := s.records.EnsureBlobIntent(ctx, identity, 1, "")
				if err != nil {
					t.Fatal(err)
				}
				if err := s.reconcileBlobIntent(ctx, orphan); err != nil {
					t.Fatal(err)
				}
				current, err := s.records.GetBlobIntentByIdentity(ctx, identity)
				if err != nil || current.ID != published.ID || current.State != tasks.IntentWaitingCache {
					t.Fatalf("orphan reconciliation changed the published replacement: %s %s %v", current.ID, current.State, err)
				}
				if _, err := s.records.SetBlobIntentState(ctx, published.ID, tasks.IntentRunning, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			orphan.ExpiresAt = time.Now().UTC().Add(-time.Minute)
			if err := s.records.SaveBlobIntent(ctx, &orphan); err != nil {
				t.Fatal(err)
			}
			if err := s.reconcileBlobIntent(ctx, orphan); err != nil {
				t.Fatal(err)
			}
			current, err := s.records.GetBlobIntent(ctx, orphan.ID)
			if err != nil || current.State != tasks.IntentCancelled || current.ErrorClass != "idle_expired" {
				t.Fatalf("orphan did not expire: %s %s %v", current.State, current.ErrorClass, err)
			}
			if sameIdentity {
				current, err = s.records.GetBlobIntentByIdentity(ctx, identity)
				if err != nil || current.ID == orphan.ID || current.State != tasks.IntentRunning {
					t.Fatalf("orphan expiry changed the current intent: %s %s %v", current.ID, current.State, err)
				}
			}
			newIdentity.Repository = "team/healthy"
			if _, created, err := s.records.EnsureBlobIntent(ctx, newIdentity, 1, ""); err != nil || !created {
				t.Fatalf("released capacity did not admit healthy work: %t %v", created, err)
			}
		})
	}
}
