package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/environment"
	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

const cleanupTimeout = 12 * time.Minute

func stepZero(ctx context.Context, current string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	markers, err := listObjects(ctx, "configmaps", handoff.RoleLabel+"="+roundRole)
	if err != nil {
		return fmt.Errorf("step-0 list round markers: %w", err)
	}
	for _, marker := range markers {
		id := testkit.ObjectString(marker, "metadata", "labels", handoff.RoundLabel)
		if id == current || testkit.ObjectString(marker, "data", "state") != "finished" {
			continue
		}
		if err := cleanRound(ctx, id, marker); err != nil {
			return fmt.Errorf("step-0 round %s: %w", id, err)
		}
	}
	return nil
}

func cleanupRun(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	if err := cleanupRunObjects(ctx, id); err != nil {
		return fmt.Errorf("cleanup %s: %w", id, err)
	}
	return nil
}

func cleanupRunObjects(ctx context.Context, id string) error {
	marker, err := testkit.KubectlGet(ctx, handoff.Namespace, "configmap", roundName(id))
	if err == nil {
		return cleanRound(ctx, id, marker)
	}
	if !testkit.IsNotFound(err) {
		return err
	}
	objects, err := listScenarioObjects(ctx, id)
	if err != nil {
		return err
	}
	for _, object := range objects {
		round := testkit.ObjectString(object, "metadata", "labels", handoff.RoundLabel)
		if round == "" {
			continue
		}
		if err := testkit.ValidateRunID(round); err != nil {
			return err
		}
		marker, err := testkit.KubectlGet(ctx, handoff.Namespace, "configmap", roundName(round))
		if err != nil {
			return err
		}
		if err := verifyRound(marker, round); err != nil {
			return err
		}
		if testkit.ObjectString(marker, "data", "state") == "prepared" {
			return cleanRound(ctx, round, marker)
		}
		return cleanScenario(ctx, id, round)
	}
	if len(objects) != 0 {
		return fmt.Errorf("round ownership for run %s could not be verified", id)
	}
	return nil
}

func verifyRound(marker fields, id string) error {
	if err := testkit.ValidateRunID(id); err != nil {
		return err
	}
	state := testkit.ObjectString(marker, "data", "state")
	if testkit.ObjectString(marker, "metadata", "labels", handoff.RoleLabel) != roundRole ||
		testkit.ObjectString(marker, "metadata", "labels", handoff.RoundLabel) != id ||
		testkit.ObjectString(marker, "metadata", "name") != roundName(id) || (state != "finished" && state != "prepared") {
		return fmt.Errorf("round %s is active or its ownership could not be verified", id)
	}
	return nil
}

func cleanRound(ctx context.Context, id string, marker fields) error {
	if err := verifyRound(marker, id); err != nil {
		return err
	}
	// A replace guarded by resourceVersion prevents env-prep handoff from racing with deletion.
	if testkit.ObjectString(marker, "data", "state") == "prepared" {
		if err := transitionRound(ctx, id, "prepared", "finished"); err != nil {
			return err
		}
	}
	objects, err := listObjects(ctx, "pods,configmaps", handoff.RoundLabel+"="+id)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for key := range testkit.Map(marker["data"]) {
		if run, ok := strings.CutPrefix(key, roundRunPrefix); ok {
			seen[run] = true
		}
	}
	for _, object := range objects {
		run := testkit.ObjectString(object, "metadata", "labels", handoff.RunLabel)
		if run != "" {
			seen[run] = true
		}
	}
	runs := make([]string, 0, len(seen))
	for run := range seen {
		runs = append(runs, run)
	}
	slices.Sort(runs)
	for _, run := range runs {
		if err := cleanScenario(ctx, run, id); err != nil {
			return err
		}
	}
	return deleteObject(ctx, marker)
}

func cleanScenario(ctx context.Context, id, round string) error {
	if err := testkit.ValidateRunID(id); err != nil {
		return err
	}
	// Only a matching dispatch-created marker authorizes uninstalling a release.
	prep, err := testkit.KubectlGet(ctx, handoff.Namespace, "configmap", prepName(id))
	if err != nil && !testkit.IsNotFound(err) {
		return err
	}
	if err == nil {
		release, err := environment.ReleaseName(testkit.ObjectString(prep, "data", "scenario"), id)
		if err != nil || testkit.ObjectString(prep, "metadata", "labels", handoff.RoleLabel) != prepRole ||
			testkit.ObjectString(prep, "metadata", "labels", handoff.RoundLabel) != round ||
			testkit.ObjectString(prep, "metadata", "annotations", handoff.ReleaseAnnotation) != release {
			return fmt.Errorf("unexpected ownership of %s", prepName(id))
		}
	}
	objects, err := listScenarioObjects(ctx, id)
	if err != nil {
		return err
	}
	slices.SortFunc(objects, func(a, b fields) int { return deletionOrder(a) - deletionOrder(b) })
	for _, object := range objects {
		if deletionOrder(object) == 2 {
			continue
		}
		if err := deleteObject(ctx, object); err != nil {
			return err
		}
	}
	if prep != nil {
		release := testkit.ObjectString(prep, "metadata", "annotations", handoff.ReleaseAnnotation)
		if err := (environment.Environment{}).DestroyPrepared(ctx, id, release); err != nil {
			return err
		}
		if err := deleteObject(ctx, prep); err != nil {
			return err
		}
	}
	remaining, err := listScenarioObjects(ctx, id)
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return fmt.Errorf("run %s still has %d labeled objects", id, len(remaining))
	}
	return nil
}
