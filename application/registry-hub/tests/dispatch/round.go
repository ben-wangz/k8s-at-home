package main

import (
	"context"
	"fmt"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

const roundRole = "dispatch-round"
const roundRunPrefix = "run."

func roundName(id string) string { return "rh-dispatch-round-" + id }

func startRound(ctx context.Context, id string) error {
	marker := namespaceObject("ConfigMap", roundName(id), map[string]string{handoff.RoleLabel: roundRole, handoff.RoundLabel: id})
	marker["data"] = map[string]string{"state": "active"}
	_, err := create(ctx, marker)
	return err
}

func completeRound(ctx context.Context, id, state string) error {
	return transitionRound(ctx, id, "active", state)
}

func finishRound(ctx context.Context, id string) error {
	// Allow the next step-0 to recover this round even after dispatch is canceled.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	if err := completeRound(ctx, id, "finished"); err != nil {
		return fmt.Errorf("mark round %s finished: %w", id, err)
	}
	return nil
}

func registerRun(ctx context.Context, id, run string) error {
	return updateRound(ctx, id, "active", roundRunPrefix+run, "true")
}

func transitionRound(ctx context.Context, id, from, to string) error {
	return updateRound(ctx, id, from, "state", to)
}

func updateRound(ctx context.Context, id, from, key, value string) error {
	marker, err := testkit.KubectlGet(ctx, handoff.Namespace, "configmap", roundName(id))
	if err != nil {
		return err
	}
	if testkit.ObjectString(marker, "metadata", "labels", handoff.RoleLabel) != roundRole ||
		testkit.ObjectString(marker, "metadata", "labels", handoff.RoundLabel) != id ||
		testkit.ObjectString(marker, "data", "state") != from {
		return fmt.Errorf("round %s is not in state %s", id, from)
	}
	testkit.Map(marker["data"])[key] = value
	_, err = writeObject(ctx, "replace", marker)
	return err
}
