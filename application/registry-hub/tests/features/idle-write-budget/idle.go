package idlewritebudget

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ben-wangz/registry-hub-tests/features/minimal/cases/support"
	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

const idleDuration = 10 * time.Minute

type idleState struct{ Tasks, Jobs, CleanupPending, RunningJobs, Sessions, SchedulerCleanupPending int64 }

type counters struct {
	At                                                                         time.Time
	Rows, DML, Commits, WAL, Timed, Requested, Batch, Legacy, Starts, Finishes int64
	StatsReset, Startup, WALReset, StatementsReset, CheckpointReset            string
}

type drops struct{ GapCount, DroppedEvents, DroppedBatches uint64 }

type window struct {
	Start, End                                                                       counters
	Before, Middle, After                                                            idleState
	InitialDrops, FinalDrops                                                         drops
	InstanceID                                                                       string
	Seconds, StatementsPerSecond, RowsPerSecond, CommitsPerSecond, WALBytesPerSecond float64
	TimedCheckpoints, RequestedCheckpoints, MergedCheckpoints, LegacyCheckpoints     int64
	Prefixes                                                                         map[string]prefixDelta
	ValidationError                                                                  string `json:"validationError,omitempty"`
}

type prefixDelta struct {
	Inserted, Updated, Deleted int
	ChangedKeysPerSecond       float64
}

func runIdle(ctx context.Context, env testkit.CaseContext) (runErr error) {
	pg, err := openPostgres(ctx, env)
	if err != nil {
		return err
	}
	auth, err := support.ReadAdminCredential(ctx, env)
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, err := pg.sql(cleanup, removeIdleCounters)
		runErr = errors.Join(runErr, err)
	}()
	if _, err := pg.sql(ctx, installIdleCounters); err != nil {
		return err
	}
	reader, err := newIdleReader(ctx, pg)
	if err != nil {
		return err
	}
	client := testkit.NewHTTPClient(8*time.Second, nil)
	api := idleAPI{client, &auth, env.AdminURL}
	for attempt := 1; attempt <= 2; attempt++ {
		name := fmt.Sprintf("window-%d", attempt)
		result, err := measure(ctx, env, reader, api, name)
		if err == nil {
			return pass(env, map[string]any{"attempt": attempt, "window": result})
		}
		if !retryIdleWindow(attempt, err) {
			return err
		}
	}
	return errors.New("idle measurement exhausted retry count")
}

type idleAPI struct {
	client   *http.Client
	auth     *testkit.BasicCredential
	endpoint string
}

func (api idleAPI) observe(ctx context.Context) (string, drops, error) {
	status, err := adminRead(ctx, api.client, api.auth, api.endpoint+"/api/v1/status")
	if err != nil {
		return "", drops{}, err
	}
	var identity struct {
		InstanceID string
		Ready      bool
	}
	if err := json.Unmarshal(status, &identity); err != nil {
		return "", drops{}, err
	}
	if identity.InstanceID == "" || !identity.Ready {
		return "", drops{}, errors.New("backend identity is missing or not ready")
	}
	events, err := adminRead(ctx, api.client, api.auth, api.endpoint+"/api/v1/events?limit=1")
	if err != nil {
		return "", drops{}, err
	}
	var coverage struct {
		Gaps       *drops
		ReadErrors map[string]string
	}
	if err := json.Unmarshal(events, &coverage); err != nil {
		return "", drops{}, err
	}
	if coverage.Gaps == nil || len(coverage.ReadErrors) > 0 {
		return "", drops{}, fmt.Errorf("diagnostic coverage unreadable: %v", coverage.ReadErrors)
	}
	return identity.InstanceID, *coverage.Gaps, nil
}

func observeIdleState(ctx context.Context, pg idleReader, api idleAPI, state *idleState) error {
	if err := pg.read(ctx, idleStateSQL, state); err != nil {
		return err
	}
	body, err := adminRead(ctx, api.client, api.auth, api.endpoint+"/metrics")
	if err != nil {
		return err
	}
	pending, found, err := testkit.PrometheusSum(body, "registry_hub_background_scheduler_pending", map[string]string{"class": "cleanup"})
	if err != nil {
		return err
	}
	if !found || pending < 0 || pending != float64(int64(pending)) {
		return errors.New("cleanup scheduler pending gauge missing or invalid")
	}
	state.SchedulerCleanupPending = int64(pending)
	return nil
}

func measure(ctx context.Context, env testkit.CaseContext, pg idleReader, api idleAPI, name string) (w window, runErr error) {
	var before, after map[string]string
	defer func() {
		w.compute(before, after)
		if runErr != nil {
			w.ValidationError = runErr.Error()
		}
		if after != nil {
			runErr = errors.Join(runErr, evidence(env, name+"-end-xmin", after))
		}
		runErr = errors.Join(runErr, evidence(env, name, w))
	}()
	var err error
	w.InstanceID, w.InitialDrops, err = api.observe(ctx)
	if err != nil {
		return w, err
	}
	if err := observeIdleState(ctx, pg, api, &w.Before); err != nil {
		return w, err
	}
	if err := pg.read(ctx, xminSQL, &before); err != nil {
		return w, err
	}
	if err := evidence(env, name+"-start-xmin", before); err != nil {
		return w, err
	}
	if err := pg.read(ctx, pg.snapshotSQL, &w.Start); err != nil {
		return w, err
	}
	if err := wait(ctx, idleDuration/2); err != nil {
		return w, err
	}
	if err := observeIdleState(ctx, pg, api, &w.Middle); err != nil {
		return w, err
	}
	if err := wait(ctx, idleDuration/2); err != nil {
		return w, err
	}
	if err := pg.read(ctx, pg.snapshotSQL, &w.End); err != nil {
		return w, err
	}
	if err := pg.read(ctx, xminSQL, &after); err != nil {
		return w, err
	}
	if err := observeIdleState(ctx, pg, api, &w.After); err != nil {
		return w, err
	}
	identity, final, err := api.observe(ctx)
	if err != nil {
		return w, err
	}
	w.FinalDrops = final
	w.compute(before, after)
	if identity != w.InstanceID {
		return w, errors.New("backend restarted during idle window")
	}
	return w, w.validate()
}

func (w *window) compute(before, after map[string]string) {
	w.Seconds = w.End.At.Sub(w.Start.At).Seconds()
	if w.Seconds <= 0 || w.Start.At.IsZero() || w.End.At.IsZero() {
		w.Seconds = 0
		return
	}
	w.StatementsPerSecond = float64(w.End.DML-w.Start.DML) / w.Seconds
	w.RowsPerSecond = float64(w.End.Rows-w.Start.Rows) / w.Seconds
	w.CommitsPerSecond = float64(w.End.Commits-w.Start.Commits) / w.Seconds
	w.WALBytesPerSecond = float64(w.End.WAL-w.Start.WAL) / w.Seconds
	w.TimedCheckpoints, w.RequestedCheckpoints = w.End.Timed-w.Start.Timed, w.End.Requested-w.Start.Requested
	w.MergedCheckpoints, w.LegacyCheckpoints = w.End.Batch-w.Start.Batch, w.End.Legacy-w.Start.Legacy
	if before != nil && after != nil {
		w.Prefixes = attribute(before, after, w.Seconds)
	}
}

type budgetError struct{ rate float64 }

func (e budgetError) Error() string {
	return fmt.Sprintf("idle DML budget exceeded: %.3f statements/s (limit 5/s)", e.rate)
}

func retryIdleWindow(attempt int, err error) bool {
	var budget budgetError
	return attempt == 1 && errors.As(err, &budget) && budget.rate > 5 && budget.rate <= 7
}

func (w window) validate() error {
	if w.Seconds < idleDuration.Seconds() {
		return errors.New("idle sample was shorter than ten minutes")
	}
	if w.Start.StatsReset != w.End.StatsReset || w.Start.WALReset != w.End.WALReset || w.Start.StatementsReset != w.End.StatementsReset || w.Start.CheckpointReset != w.End.CheckpointReset || w.Start.Startup != w.End.Startup || min(w.StatementsPerSecond, w.RowsPerSecond, w.CommitsPerSecond, w.WALBytesPerSecond) < 0 || min(w.TimedCheckpoints, w.RequestedCheckpoints, w.MergedCheckpoints, w.LegacyCheckpoints) < 0 {
		return errors.New("database counters reset during idle window")
	}
	for _, state := range []idleState{w.Before, w.Middle, w.After} {
		if state.Tasks+state.Jobs+state.RunningJobs+state.Sessions != 0 {
			return fmt.Errorf("sample was not idle: %+v", state)
		}
	}
	if w.End.Starts != w.Start.Starts || w.End.Finishes != w.Start.Finishes {
		return fmt.Errorf("queue activity during window: starts=%d finishes=%d", w.End.Starts-w.Start.Starts, w.End.Finishes-w.Start.Finishes)
	}
	if steadilyGrows(w.Before.CleanupPending, w.Middle.CleanupPending, w.After.CleanupPending) || steadilyGrows(w.Before.SchedulerCleanupPending, w.Middle.SchedulerCleanupPending, w.After.SchedulerCleanupPending) {
		return errors.New("cleanup backlog grew throughout the window")
	}
	if w.FinalDrops != w.InitialDrops {
		return fmt.Errorf("diagnostic gaps or drop counters changed: %+v to %+v", w.InitialDrops, w.FinalDrops)
	}
	if w.LegacyCheckpoints != 0 || float64(w.MergedCheckpoints) > w.Seconds/30 {
		return fmt.Errorf("queue checkpoints exceeded budget: merged=%d legacy=%d in %.3fs", w.MergedCheckpoints, w.LegacyCheckpoints, w.Seconds)
	}
	if w.StatementsPerSecond > 5 {
		return budgetError{w.StatementsPerSecond}
	}
	return nil
}

func steadilyGrows(first, middle, last int64) bool { return first < middle && middle < last }

func attribute(before, after map[string]string, seconds float64) map[string]prefixDelta {
	result := map[string]prefixDelta{}
	bump := func(key string, added, changed, deleted int) {
		parts := strings.Split(key, "/")
		depth := min(2, len(parts))
		if strings.HasPrefix(key, "leases/background/") || strings.HasPrefix(key, "background/v1/") || strings.HasPrefix(key, "diagnostics/") {
			depth = min(3, len(parts))
		}
		prefix := strings.Join(parts[:depth], "/")
		value := result[prefix]
		value.Inserted += added
		value.Updated += changed
		value.Deleted += deleted
		value.ChangedKeysPerSecond = float64(value.Inserted+value.Updated+value.Deleted) / seconds
		result[prefix] = value
	}
	for key, value := range after {
		if old, ok := before[key]; !ok {
			bump(key, 1, 0, 0)
		} else if old != value {
			bump(key, 0, 1, 0)
		}
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			bump(key, 0, 0, 1)
		}
	}
	return result
}
