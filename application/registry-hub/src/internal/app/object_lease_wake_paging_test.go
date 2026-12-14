package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/diagnostics"
	"registry-hub/internal/lease"
	"registry-hub/internal/storage"
	"registry-hub/internal/storage/dbstate"
	"registry-hub/internal/tasks"
)

func TestDirectedObjectLeaseWakeContinuesAfterDeniedAdmissionAndAcrossPages(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) { testDirectedObjectLeaseWakePages(t, driver) })
	}
}

func testDirectedObjectLeaseWakePages(t *testing.T, driver string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	address := filepath.Join(t.TempDir(), "state.db")
	if driver == "postgres" {
		address = os.Getenv("REGISTRY_HUB_TEST_LEASE_WAKE_POSTGRES_DSN")
		if address == "" {
			t.Skip("requires an isolated PostgreSQL lease wake database")
		}
	}
	store, err := dbstate.Open(ctx, driver, address, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	gate, err := newWriteGate(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := tasks.NewManager(store, 1, 128, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	s := &Service{store: store, tasks: manager, gate: gate, objectLeaseWakes: make(chan objectLeaseWakeHint, 4)}
	s.backgroundSlots = make(chan struct{}, 1)
	s.backgroundSlots <- struct{}{}
	writer := lease.NewManager(s.store)
	resource := "objects/many-waiters"
	otherResource := "objects/small-wait"
	largeLease, err := writer.Acquire(ctx, resource, "writer", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	otherLease, err := writer.Acquire(ctx, otherResource, "writer", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var waiters []tasks.Task
	for i := 0; i < 66; i++ {
		task := createObjectLeaseWaiter(t, manager, fmt.Sprintf("large-%d", i), resource)
		waiters = append(waiters, task)
	}
	slices.SortFunc(waiters, func(a, b tasks.Task) int { return strings.Compare(objectLeaseWaitKey(a), objectLeaseWaitKey(b)) })
	behind := waiters[0]
	for _, task := range waiters[1:] {
		if err := s.registerObjectLeaseWait(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	small := createObjectLeaseWaiter(t, manager, "small", otherResource)
	if err := s.registerObjectLeaseWait(ctx, small); err != nil {
		t.Fatal(err)
	}
	for _, held := range []lease.Lease{largeLease, otherLease} {
		if err := writer.Release(ctx, held); err != nil {
			t.Fatal(err)
		}
	}
	prefix := objectLeaseResourcePrefix(resource)
	s.diagnosticEvents = make(chan diagnostics.Event, 8)

	continued, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	finished := make(chan string, 2)
	go func() {
		defer close(done)
		continuedOnce := false
		s.runObjectLeaseWakeLoop(ctx, nil, func(ctx context.Context, scanPrefix, after string) (string, bool) {
			if scanPrefix == prefix && after != "" && !continuedOnce {
				continuedOnce = true
				close(continued)
				select {
				case <-ctx.Done():
				case <-resume:
				}
			}
			next, deferred := s.scanObjectLeaseWakePage(ctx, scanPrefix, after)
			if next == "" && !deferred {
				select {
				case finished <- scanPrefix:
				case <-ctx.Done():
				}
			}
			return next, deferred
		})
	}()
	defer func() { cancel(); <-done }()
	s.signalObjectLeaseRelease(resource)
	select {
	case event := <-s.diagnosticEvents:
		if event.WorkKind != objectLeaseWakeDirected || event.Stage != "admission" || event.Result != "budget_yield" {
			t.Fatalf("expected the loop to report denied admission, got %+v", event)
		}
	case <-ctx.Done():
		t.Fatal("the loop did not attempt admission with the slot occupied")
	}
	assertObjectLeaseTaskStatus(t, manager, waiters[1].ID, tasks.WaitingDeps)
	<-s.backgroundSlots
	select {
	case <-continued:
	case <-ctx.Done():
		t.Fatal("the original hint did not resume with an advanced cursor")
	}
	// Publish a lower-sorting link behind the first page cursor while the lane is busy.
	if err := writeObjectLeaseWaitLink(t, store, behind); err != nil {
		t.Fatal(err)
	}
	s.signalObjectLeaseRelease(otherResource)
	s.signalObjectLeaseRelease(resource)
	s.signalObjectLeaseRelease(resource)
	close(resume)
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case prefix := <-finished:
			if len(seen) == 0 && prefix != objectLeaseResourcePrefix(otherResource) {
				t.Fatal("the small resource waited for every page of the large resource")
			}
			seen[prefix] = true
		case <-ctx.Done():
			t.Fatal("directed scans did not finish without fallback or a second release")
		}
	}
	if err := waitForObjectLeaseScan(ctx, finished, prefix); err != nil {
		t.Fatal("the behind-cursor link was not revisited", err)
	}
	for _, task := range append(waiters, small) {
		assertObjectLeaseTaskStatus(t, manager, task.ID, tasks.Pending)
	}
}

func writeObjectLeaseWaitLink(t *testing.T, store storage.Store, task tasks.Task) error {
	t.Helper()
	data, err := json.Marshal(objectLeaseWait{Resource: task.WaitResourceKey, TaskID: task.ID})
	if err != nil {
		return err
	}
	_, err = store.Put(t.Context(), objectLeaseWaitKey(task), bytes.NewReader(data), int64(len(data)), storage.PutOptions{IfAbsent: true})
	return err
}

func waitForObjectLeaseScan(ctx context.Context, pages <-chan string, prefix string) error {
	for {
		select {
		case got := <-pages:
			if got == prefix {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
