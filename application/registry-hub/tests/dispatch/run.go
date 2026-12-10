package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/environment"
	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/runner"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func runRound(ctx context.Context, opt options) (code int, err error) {
	runtime, err := resolveOptions(ctx, &opt)
	if err != nil {
		return 2, err
	}
	if opt.prepared {
		if runtime == nil {
			return 2, fmt.Errorf("runner-smoke has no prepared environment")
		}
		err = usePrepared(ctx, &opt)
	} else {
		err = startRound(ctx, opt.id)
	}
	if err != nil {
		return 2, err
	}
	fmt.Printf("Round %s in %s\n", opt.id, handoff.Namespace)
	defer func() {
		finalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
		defer cancel()
		finishErr := completeRound(finalCtx, opt.id, "finished")
		if finishErr == nil && code == 0 && !opt.retainSuccess {
			finishErr = cleanupRun(context.WithoutCancel(ctx), opt.id)
		}
		if finishErr != nil {
			err = errors.Join(err, finishErr)
			if code == 0 {
				code = 2
			}
		}
	}()
	if err := stepZero(ctx, opt.id); err != nil {
		return 2, err
	}
	for _, scenario := range opt.scenarios {
		id := opt.id
		if len(opt.scenarios) > 1 {
			id, err = testkit.GenerateRunID()
			if err != nil {
				return 2, err
			}
		}
		if err := registerRun(ctx, opt.id, id); err != nil {
			return 2, err
		}
		result, runErr := runScenario(ctx, runtime, opt, id, scenario)
		if runErr != nil {
			fmt.Printf("BLOCKED-ENVIRONMENT %s (run %s): %v\n", scenario, id, runErr)
			code = 2
			continue
		}
		data, encodeErr := result.Encode()
		if encodeErr != nil {
			return 2, encodeErr
		}
		fmt.Println(string(data))
		if result.ExitCode == 1 {
			return 1, nil
		}
		if result.ExitCode == 2 {
			fmt.Printf("BLOCKED-ENVIRONMENT %s (run %s)\n", scenario, id)
			code = 2
		}
	}
	return code, nil
}

func runScenario(ctx context.Context, runtime *runner.Runtime, opt options, id, scenario string) (handoff.Result, error) {
	budget := 105
	var release string
	if scenario != handoff.SmokeScenario {
		if runtime == nil {
			return handoff.Result{}, fmt.Errorf("missing scenario registry")
		}
		var requiresState bool
		var err error
		budget, requiresState, err = runtime.DispatchPlan(scenario, opt.selected)
		if err != nil {
			return handoff.Result{}, err
		}
		if requiresState && handoff.ImageDigest(opt.stateImage) == "" {
			return handoff.Result{}, fmt.Errorf("environment: scenario %s requires --state-fixture-image pinned by SHA-256", scenario)
		}
		release, err = environment.ReleaseName(scenario, id)
		if err != nil {
			return handoff.Result{}, err
		}
		if !opt.prepared {
			if err := prepare(ctx, runtime, opt, id, scenario); err != nil {
				return handoff.Result{}, err
			}
		}
	}
	pod, err := create(ctx, podObject(opt, id, scenario, release, opt.revision, opt.upstreamImage, budget))
	if err != nil {
		return handoff.Result{}, err
	}
	uid := testkit.ObjectString(pod, "metadata", "uid")
	if uid == "" {
		return handoff.Result{}, fmt.Errorf("created Pod has no UID")
	}
	fmt.Printf("Pod %s for %s (run %s)\n", podName(id), scenario, id)
	return awaitPod(ctx, opt, id, scenario, opt.revision, uid, budget)
}
