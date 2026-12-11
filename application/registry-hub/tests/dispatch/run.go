package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	upstream "github.com/ben-wangz/registry-hub-tests/features/upstream-auth-transport"
	"github.com/ben-wangz/registry-hub-tests/internal/fixtureimage"
	"github.com/ben-wangz/registry-hub-tests/internal/statefixture"

	"github.com/ben-wangz/registry-hub-tests/internal/environment"
	"github.com/ben-wangz/registry-hub-tests/internal/handoff"
	"github.com/ben-wangz/registry-hub-tests/internal/runner"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

func runRound(ctx context.Context, opt options, stepZeroTimeout time.Duration) (code int, err error) {
	runtime, err := resolveOptions(ctx, &opt)
	if err != nil {
		return 2, err
	}
	if err := resolveFixtureImages(ctx, runtime, &opt); err != nil {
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
		if finishErr := finalizeRun(ctx, opt.id, code == 0 && !opt.retainSuccess); finishErr != nil {
			err = errors.Join(err, finishErr)
			if code == 0 {
				code = 2
			}
		}
	}()
	if err := stepZero(ctx, opt.id, stepZeroTimeout); err != nil {
		return 2, err
	}
	for index, scenario := range opt.scenarios {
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
		if shouldQuiesce(result, scenario, index+1 < len(opt.scenarios)) {
			if err := quiescePassedScenario(ctx, opt.id, id, scenario); err != nil {
				return 2, fmt.Errorf("environment: quiesce %s (%s): %w", scenario, id, err)
			}
		}
		if result.ExitCode == 2 {
			fmt.Printf("BLOCKED-ENVIRONMENT %s (run %s)\n", scenario, id)
			code = 2
		}
	}
	return code, nil
}

func finalizeRun(ctx context.Context, id string, clean bool) error {
	if err := finishRound(ctx, id); err != nil {
		return err
	}
	if clean {
		return cleanupRun(ctx, id)
	}
	return nil
}

func runScenario(ctx context.Context, runtime *runner.Runtime, opt options, id, scenario string) (handoff.Result, error) {
	budget := 105
	var release string
	if scenario != handoff.SmokeScenario {
		if runtime == nil {
			return handoff.Result{}, fmt.Errorf("missing scenario registry")
		}
		var err error
		budget, _, _, err = runtime.DispatchPlan(scenario, opt.selected)
		if err != nil {
			return handoff.Result{}, err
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

func resolveFixtureImages(ctx context.Context, runtime *runner.Runtime, opt *options) error {
	needsState, needsUpstream := opt.stateImage != "", opt.upstreamImage != ""
	for _, scenario := range opt.scenarios {
		if scenario == handoff.SmokeScenario {
			continue
		}
		_, state, upstream, err := runtime.DispatchPlan(scenario, opt.selected)
		if err != nil {
			return err
		}
		needsState = needsState || state
		needsUpstream = needsUpstream || upstream
	}
	if needsState {
		current, err := statefixture.ResolveImage(ctx, opt.root)
		if err != nil {
			return err
		}
		opt.stateImage, err = fixtureimage.Match(opt.stateImage, current, statefixture.BuildScript)
		if err != nil {
			return err
		}
	}
	if needsUpstream {
		current, err := upstream.ResolveProxyImage(ctx, opt.root)
		if err != nil {
			return err
		}
		opt.upstreamImage, err = fixtureimage.Match(opt.upstreamImage, current, upstream.BuildScript)
		if err != nil {
			return err
		}
	}
	return nil
}
