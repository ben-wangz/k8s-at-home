package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"registry-hub/internal/storage"
	"registry-hub/internal/workqueue"
)

func TestNotificationWaitResumesAcrossWorkers(t *testing.T) {
	for _, order := range []string{"child-first", "parent-first", "signal-missed"} {
		t.Run(order, func(t *testing.T) {
			ctx := context.Background()
			svc, _, _ := newTerminalDemandFixture(t)
			other := &Service{store: svc.store}
			q := svc.backgroundQueue()
			parent := claimNotificationFixture(t, q, "notify", "parent", "source")
			child := claimNotificationFixture(t, q, "wake_root", parent.ID+"/root", "root")
			p := notificationProgress{Phase: 2}
			cause := svc.notificationChild(ctx, &parent, &p, "root")
			wait, ok := workqueue.Dependency(cause)
			if !ok || wait.WorkID != child.ID || p.ConfirmedTargets != 0 {
				t.Fatalf("wait = %#v, progress = %#v", cause, p)
			}
			if order == "child-first" {
				if err := other.finishBackgroundJob(ctx, q, &child, nil, true, nil); err != nil {
					t.Fatal(err)
				}
			}
			if order == "signal-missed" {
				wait.RecheckAt = time.Now().Add(-time.Second)
				if err := q.Finish(ctx, &parent, p, false, cause); err != nil {
					t.Fatal(err)
				}
				if err := q.Finish(ctx, &child, nil, true, nil); err != nil {
					t.Fatal(err)
				}
			} else if err := svc.finishBackgroundJob(ctx, q, &parent, p, false, cause); err != nil {
				t.Fatal(err)
			}
			if order == "parent-first" {
				stored, err := q.Read(ctx, "notify", parent.ID)
				if err != nil || stored.WaitReason != notificationDependency || stored.RetryCount != 0 {
					t.Fatalf("durable wait = %#v, %v", stored, err)
				}
				if _, err := q.Claim(ctx, stored); !errors.Is(err, storage.ErrConditionFailed) {
					t.Fatalf("claimed sleeping parent: %v", err)
				}
				if err := other.finishBackgroundJob(ctx, q, &child, nil, true, nil); err != nil {
					t.Fatal(err)
				}
			}
			stored, err := q.Read(ctx, "notify", parent.ID)
			if err != nil || (order != "signal-missed" && stored.WaitReason != "") {
				t.Fatalf("resumed parent = %#v, %v", stored, err)
			}
			stored, err = q.Claim(ctx, stored)
			if err != nil {
				t.Fatal(err)
			}
			if err := other.notificationChild(ctx, &stored, &p, "root"); err != nil || p.ConfirmedTargets != 1 {
				t.Fatalf("confirmation = %#v, %v", p, err)
			}
		})
	}
}

func claimNotificationFixture(t *testing.T, q workqueue.Queue, kind, source, payload string) workqueue.Job {
	t.Helper()
	ctx := context.Background()
	job, err := q.Enqueue(ctx, kind, source, payload, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	job, err = q.Claim(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	return job
}
