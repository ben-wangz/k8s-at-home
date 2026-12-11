package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases"
	"github.com/ben-wangz/registry-hub-tests/internal/environment"
	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/runner"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

const prepRole = "prepared-environment"

func resolveOptions(ctx context.Context, opt *options) (*runner.Runtime, error) {
	if opt.root == "" {
		result, err := testkit.Command(ctx, "git", "rev-parse", "--show-toplevel")
		if err != nil {
			return nil, err
		}
		opt.root = strings.TrimSpace(string(result.Stdout))
	}
	if opt.revision == "" {
		result, err := testkit.Command(ctx, "git", "-C", opt.root, "rev-parse", "HEAD")
		if err != nil {
			return nil, err
		}
		opt.revision = strings.TrimSpace(string(result.Stdout))
	}
	if !handoff.CommitOK(opt.revision) {
		return nil, fmt.Errorf("expected a full repository commit")
	}
	if len(opt.scenarios) == 1 && opt.scenarios[0] == handoff.SmokeScenario {
		return nil, nil
	}
	// Environment preparation and the image must use the same tracked fixtures.
	result, err := testkit.Command(ctx, "git", "-C", opt.root, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(result.Stdout)) != opt.revision {
		return nil, fmt.Errorf("runner revision must match the environment checkout")
	}
	result, err = testkit.Command(ctx, "git", "-C", opt.root, "status", "--porcelain", "--untracked-files=all", "--", "application/registry-hub/chart", "application/registry-hub/tests", "application/registry-hub/src")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(result.Stdout)) != "" {
		return nil, fmt.Errorf("commit or remove pending chart, test and source changes before dispatching")
	}
	registered, err := cases.Registry()
	if err != nil {
		return nil, err
	}
	return runner.New(opt.root, registered)
}

func prepareOnly(ctx context.Context, opt options) (err error) {
	runtime, err := resolveOptions(ctx, &opt)
	if err != nil {
		return err
	}
	if runtime == nil {
		return fmt.Errorf("runner-smoke requires no environment preparation")
	}
	if _, _, _, err := runtime.DispatchPlan(opt.scenarios[0], opt.selected); err != nil {
		return err
	}
	if err := startRound(ctx, opt.id); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if finishErr := finishRound(ctx, opt.id); finishErr != nil {
				err = errors.Join(err, finishErr)
			}
		}
	}()
	if err := stepZero(ctx, opt.id, cleanupTimeout); err != nil {
		return err
	}
	if err := registerRun(ctx, opt.id, opt.id); err != nil {
		return err
	}
	if err := prepare(ctx, runtime, opt, opt.id, opt.scenarios[0]); err != nil {
		return err
	}
	return completeRound(ctx, opt.id, "prepared")
}

func prepare(ctx context.Context, runtime *runner.Runtime, opt options, id, scenario string) error {
	if _, err := runtime.Environment.UseImageReference(opt.sutImage); err != nil {
		return err
	}
	release, err := environment.ReleaseName(scenario, id)
	if err != nil {
		return err
	}
	if exists, err := runtime.Environment.ReleaseExists(ctx, release); err != nil || exists {
		if err != nil {
			return err
		}
		return fmt.Errorf("Helm release %s already exists", release)
	}
	prep := namespaceObject("ConfigMap", prepName(id), map[string]string{handoff.RunLabel: id, handoff.RoleLabel: prepRole, handoff.RoundLabel: opt.id})
	testkit.Map(prep["metadata"])["annotations"] = map[string]string{handoff.ReleaseAnnotation: release, handoff.RevisionAnnotation: opt.revision}
	prep["data"] = map[string]string{"scenario": scenario, "image": opt.sutImage, "state": "preparing"}
	prep, err = create(ctx, prep)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "rh-env-prep-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	values, err := runtime.PrepareValues(ctx, scenario, id, dir, opt.sutImage)
	if err != nil {
		return err
	}
	if err := runtime.Environment.Deploy(ctx, release, filepath.Join(dir, "scenario-values.yaml"), filepath.Join(dir, "environment-values.yaml")); err != nil {
		return err
	}
	values["scenario"], values["image"], values["state"] = scenario, opt.sutImage, "ready"
	prep["data"], prep["immutable"] = values, true
	if _, err := writeObject(ctx, "replace", prep); err != nil {
		return err
	}
	fmt.Printf("Prepared Helm release %s in %s\n", release, handoff.Namespace)
	return nil
}

func usePrepared(ctx context.Context, opt *options) error {
	prep, err := testkit.KubectlGet(ctx, handoff.Namespace, "configmap", prepName(opt.id))
	if err != nil {
		return err
	}
	data := testkit.Map(prep["data"])
	if data["state"] != "ready" || data["scenario"] != opt.scenarios[0] ||
		testkit.ObjectString(prep, "metadata", "annotations", handoff.RevisionAnnotation) != opt.revision ||
		testkit.ObjectString(prep, "metadata", "labels", handoff.RoundLabel) != opt.id {
		return fmt.Errorf("prepared environment does not match the requested scenario or commit")
	}
	image := testkit.String(data["image"])
	if opt.sutImage != "" && opt.sutImage != image {
		return fmt.Errorf("backend image differs from the prepared environment")
	}
	opt.sutImage = image
	return transitionRound(ctx, opt.id, "prepared", "active")
}
