package main

import (
	"context"
	"fmt"

	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

const roundRole = "dispatch-round"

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

func transitionRound(ctx context.Context, id, from, to string) error {
	marker, err := testkit.KubectlGet(ctx, handoff.Namespace, "configmap", roundName(id))
	if err != nil {
		return err
	}
	if testkit.ObjectString(marker, "metadata", "labels", handoff.RoleLabel) != roundRole || testkit.ObjectString(marker, "data", "state") != from {
		return fmt.Errorf("round %s is not in state %s", id, from)
	}
	marker["data"] = map[string]string{"state": to}
	_, err = writeObject(ctx, "replace", marker)
	return err
}
