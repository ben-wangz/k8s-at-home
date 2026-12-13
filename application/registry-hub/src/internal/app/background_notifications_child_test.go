package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
)

func TestArchitectNotificationConfirmsCompactedCompletion(t *testing.T) {
	architectCheckChildOutcome(t, true)
}

func TestArchitectNotificationDoesNotRetryFailedChildAsNormalYield(t *testing.T) {
	architectCheckChildOutcome(t, false)
}

func architectCheckChildOutcome(t *testing.T, compacted bool) {
	t.Helper()
	ctx := context.Background()
	svc, manager, records := newTerminalDemandFixture(t)
	intent := newReadyBlobIntent(t, ctx, manager, records)
	root := newDemandRootTask(t, ctx, manager, "architect-confirm")
	linkRootBlobDemand(t, ctx, records, intent.ID, root.ID, strings.Repeat("5", 32), "architect-scope", strings.Repeat("d", 32))
	intent, err := records.GetBlobIntent(ctx, intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	q := svc.backgroundQueue()
	parentSource := blobNotification{IntentID: intent.ID, Identity: intent.Identity, State: intent.State, Generation: intent.Generation, CacheVersion: intent.CacheVersion, DemandRevision: intent.DemandRevision}
	parent, err := q.Enqueue(ctx, "notify", notificationSource(intent, ""), parentSource, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	childSource := parent.ID + "/" + root.ID
	child, err := q.Enqueue(ctx, "wake_root", childSource, root.ID, parent.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	child, err = q.Claim(ctx, child)
	if err != nil {
		t.Fatal(err)
	}
	var cause error
	if !compacted {
		cause = storage.ErrCorruptObject
	}
	if err := q.Finish(ctx, &child, nil, compacted, cause); err != nil {
		t.Fatal(err)
	}
	if compacted {
		receipt, err := q.Read(ctx, "wake_root", child.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := q.PersistCompletionMarker(ctx, receipt); err != nil {
			t.Fatal(err)
		}
		if err := svc.store.DeleteIfMatch(ctx, workqueue.ReceiptKey("wake_root", child.ID), receipt.Version); err != nil {
			t.Fatal(err)
		}
		replayed, err := q.Enqueue(ctx, "wake_root", childSource, root.ID, parent.CreatedAt)
		if err != nil || replayed.State != "done" {
			t.Fatalf("marker setup: state=%q err=%v", replayed.State, err)
		}
	}
	parent.Progress, err = json.Marshal(notificationProgress{Phase: 2})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		out, done, stepErr := svc.notificationStep(ctx, &parent)
		p := out.(notificationProgress)
		if compacted && p.ConfirmedTargets > 0 {
			return
		}
		if !compacted && (stepErr != nil || done) {
			return
		}
		parent.Progress, err = json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
	}
	if compacted {
		t.Fatal("parent did not consume the child's durable completion marker")
	}
	t.Fatal("terminal failed child kept parent on the same cursor as an ordinary yield")
}
