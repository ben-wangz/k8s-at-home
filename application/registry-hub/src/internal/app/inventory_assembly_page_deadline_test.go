package app

import (
	"context"
	"errors"
	"io"
	"registry-hub/internal/inventory"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestInventoryAssemblyRecoversImmutablePageAfterLostAcknowledgement(t *testing.T) {
	for _, outcome := range []string{"confirmed", "batch deadline"} {
		t.Run(outcome, func(t *testing.T) {
			s, store, leader, state := seedInventoryAssembly(t)
			s.cfg.Inventory.BatchTimeout = 6 * time.Second
			revision := prepareInventoryAssemblyWithPendingImages(t, s, store, &state, 1)
			pageFault := &inventoryPageAckFault{
				Store: store.Store, expires: outcome == "batch deadline",
				key: strings.TrimSuffix(store.assemblyKey, "assembly.json") + "reference/00000000.json",
			}
			store.Store = pageFault
			guarded := func(ctx context.Context, holder lease.Lease) context.Context {
				return inventory.WithWriteGuard(ctx, func(ctx context.Context) error {
					return s.tasks.Leases().Validate(ctx, holder)
				})
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(guarded(t.Context(), leader), s.cfg.Inventory.BatchTimeout)
				defer cancel()
				err := s.runInventoryBatch(ctx, leader, &state)
				if pageFault.expires {
					if !errors.Is(err, storage.ErrUnknownCommit) || !errors.Is(err, context.DeadlineExceeded) || store.checkpointWrites != 1 {
						t.Fatalf("unconfirmed page lost its error: err=%v checkpoints=%d", err, store.checkpointWrites)
					}
				} else if err != nil || store.publicationCheckpoint != 5 {
					t.Fatalf("confirmed page did not reach fenced publication: err=%v phase=%d", err, store.publicationCheckpoint)
				}
			})
			page, err := pageFault.Head(t.Context(), pageFault.key)
			if err != nil {
				t.Fatal(err)
			}
			wantPuts := 1
			if pageFault.expires {
				if got := readInventoryAssemblyRevision(t, store); got != revision+1 {
					t.Fatalf("unconfirmed page advanced the assembly cursor: rev=%d want=%d", got, revision+1)
				}
				leader = takeOverInventoryAssembly(t, s, leader, &state, 1)
				finishInventoryAssembly(t, guarded(t.Context(), leader), s, leader, &state)
				wantPuts++
			}
			replayed, err := pageFault.Head(t.Context(), pageFault.key)
			if err != nil || replayed.Version != page.Version || pageFault.puts != wantPuts {
				t.Fatalf("published page version=%q want=%q, puts=%d want=%d, err=%v", replayed.Version, page.Version, pageFault.puts, wantPuts, err)
			}
		})
	}
}

func prepareInventoryAssemblyWithPendingImages(t *testing.T, s *Service, store *assemblyCheckpointStore, state *inventoryCheckpoint, pending int) uint64 {
	t.Helper()
	warmInventoryAssembly(t, s, store, state)
	for range inventoryAssemblyImages {
		checkpoint, _, err := inventory.Read[struct {
			Revision uint64
			Images   map[string][]inventory.Image
		}](t.Context(), store.Store, store.assemblyKey)
		if err != nil {
			t.Fatal(err)
		}
		if len(checkpoint.Images["reference"]) == inventoryAssemblyImages-pending {
			return checkpoint.Revision
		}
		if done, err := s.inventory.ResumeWriter(*state.Build).AssembleStep(t.Context(), s.cfg.Inventory.BatchSize); done || err != nil {
			t.Fatalf("preparing page flush: done=%v err=%v", done, err)
		}
	}
	t.Fatal("assembly did not reach the requested pending image count")
	return 0
}

func takeOverInventoryAssembly(t *testing.T, s *Service, old lease.Lease, state *inventoryCheckpoint, steps uint64) lease.Lease {
	t.Helper()
	ctx := t.Context()
	if err := s.tasks.Leases().Release(ctx, old); err != nil {
		t.Fatal(err)
	}
	next, err := s.tasks.Leases().Acquire(ctx, "inventory/builder", "assembly-takeover", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.claimInventory(ctx, next, state); err != nil || state.Steps != steps || state.BuildPhase != 4 {
		t.Fatalf("takeover did not reload the last outer checkpoint: phase=%d steps=%d err=%v", state.BuildPhase, state.Steps, err)
	}
	if err := s.runInventoryBatch(ctx, old, state); !errors.Is(err, lease.ErrLost) {
		t.Fatalf("previous owner was not fenced: %v", err)
	}
	return next
}

type inventoryPageAckFault struct {
	storage.Store
	key     string
	expires bool
	puts    int
}

func (s *inventoryPageAckFault) Put(ctx context.Context, key string, body io.Reader, size int64, opts storage.PutOptions) (storage.Entry, error) {
	entry, err := s.Store.Put(ctx, key, body, size, opts)
	if key == s.key {
		s.puts++
		if s.puts == 1 && err == nil {
			if s.expires {
				<-ctx.Done()
			}
			err = errors.Join(storage.ErrUnknownCommit, ctx.Err())
		}
	}
	return entry, err
}

func (s *inventoryPageAckFault) Get(ctx context.Context, key string) (storage.Object, error) {
	if key == s.key && ctx.Err() != nil {
		return storage.Object{}, ctx.Err()
	}
	return s.Store.Get(ctx, key)
}
