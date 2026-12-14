# Observability

See [diagnostics.md](diagnostics.md) for the read-only management APIs, worker/error history, conditional retries, transfer reservations and physical storage inventory configuration.

Inventory backfill progress is available through authenticated `GET /api/v1/images/status`, independently of snapshot readiness. Monitor `registry_hub_inventory_last_progress_timestamp_seconds` and `registry_hub_inventory_checkpoint_steps` to detect stalled work. Budget yields increment the `inventory_budget_yield` event; genuine failures increment `inventory_projection_error`. Task and digest identifiers are available through management status, without becoming metric labels.

Image inventory exports `registry_hub_inventory_images{scope,category}`, `registry_hub_inventory_last_publish_timestamp_seconds`, `registry_hub_inventory_observed_timestamp_seconds`, `registry_hub_inventory_coverage_complete`, and `registry_hub_inventory_batch_duration_seconds`. Compute snapshot age from the observation timestamp. Projection failures and successful publications also increment `registry_hub_events_total` with `inventory_projection_error` and `inventory_snapshot_published`. See [inventory.md](inventory.md) for coverage and freshness semantics.

## Health

Both backend listeners expose unauthenticated health endpoints:

| Endpoint | Meaning |
| --- | --- |
| `/healthz` | The process can serve HTTP. Upstream failures do not make this fail. |
| `/readyz` | The backend can accept Registry work: startup completed, storage and internal Distribution checks pass, and the GC gate is open with no recovery barrier or exclusive operation. Shutdown makes this return `503`. |

Storage and Distribution health have independent schedules, currently every 30 seconds with separate 15-second deadlines. Statistics and cleanup scans cannot occupy either probe worker. Results become stale after 90 seconds; readiness also checks their age. `GET /api/v1/images/status` exposes each probe's last result, last execution, last success, and validity period. Gate transitions update readiness immediately. Readiness is not a per-request guarantee. An unavailable public upstream does not by itself make the backend unready. A closed GC gate can leave reads available while `/readyz` returns `503` because Registry writes and solidification are blocked.

For the default release:

```sh
NAMESPACE=develop
RELEASE=registry-hub
FULLNAME="${RELEASE}-registry-hub"
ADMIN_URL="http://${FULLNAME}-admin.${NAMESPACE}.svc:8081"

curl --fail --silent --show-error "$ADMIN_URL/healthz"
curl --fail --silent --show-error "$ADMIN_URL/readyz"
```

Use a reachable Service DNS address or ClusterIP. An HTTP `200` with an empty body is a successful health response.

## Logs

The backend writes structured JSON logs to stderr. Read them through Kubernetes:

Storage failure records include a bounded operation and error class. When available, `request_id` identifies the Hub request, `operation_id` identifies the solidification task or background job, and `s3_request_id` is the object store's request ID for matching storage-provider logs. Credentials, request bodies, and object keys are not logged.

```sh
kubectl -n "$NAMESPACE" logs \
  -l "app.kubernetes.io/instance=${RELEASE},app.kubernetes.io/component=backend" \
  --all-containers=false --tail=100
```

Registry request logs include `request_id`, `operation`, `method`, numeric `status`, `latency_ms`, `cache_source`, and `error_class`. Storage failures also produce warning logs. A warning at startup records disabled client authentication.

Use request IDs to correlate request log entries, and the admin task list to inspect durable work by authority, repository, or digest. Credentials and sensitive upstream responses are excluded from logs and admin output.

## Metrics

The private admin listener exposes Prometheus metrics at `/metrics`. Use an admin credential with `observe` or `task-admin` permission, such as the temporary netrc file prepared in [Security](security.md#generated-admin-credentials):

```sh
curl --fail --silent --show-error --netrc-file "$ADMIN_NETRC" \
  "$ADMIN_URL/metrics"
```

Configure your monitoring system to scrape this Service with Basic or Bearer authentication from a protected credential source. The chart does not create a ServiceMonitor or install a monitoring stack.

| Metric | What to watch |
| --- | --- |
| `registry_hub_requests_total`, `registry_hub_request_duration_seconds` | Request outcome and latency by operation and cache source. The `status` label uses HTTP reason text, such as `Service Unavailable`. |
| `registry_hub_upstream_requests_total`, `registry_hub_events_total` | Upstream outcomes, retries, and validation events. |
| `registry_hub_tasks`, `registry_hub_tasks_by_kind_state`, `registry_hub_tasks_runnable`, `registry_hub_tasks_waiting` | Durable work by state and kind, plus runnable and waiting totals. |
| `registry_hub_blob_intents`, `registry_hub_blob_intent_limit` | Durable blob intent records by bounded state and the configured active-intent limit. |
| `registry_hub_task_waiting`, `registry_hub_task_retry_attempts`, `registry_hub_task_cancellations`, `registry_hub_solidification_recovery_unknown`, `registry_hub_task_errors` | Bounded wait reasons, retry attempts, cancellation phases, unresolved recovery, and error classes. |
| `registry_hub_storage_warnings_total`, `registry_hub_storage_operation_duration_seconds` | Unexpected storage failures and storage latency. |
| `registry_hub_cache_bytes`, `registry_hub_cache_cleanup_pending_objects` | Temporary cache usage and eligible cleanup backlog. |
| `registry_hub_distribution_api_errors_total`, `registry_hub_distribution_response_validation_failures_total` | Internal Registry errors and invalid responses. |
| `registry_hub_referrer_repair_pending`, `registry_hub_referrer_reconcile_total` | Pending repair and reconciliation outcomes. |
| `registry_hub_gc_gate`, `registry_hub_gc_runs_total`, `registry_hub_gc_blockers` | Write gate state, GC outcomes, and active blockers by bounded reason. |
| `registry_hub_solidification_protection_sessions`, `registry_hub_solidification_distribution_reserved_bytes` | Active protection sessions and reserved unanchored Distribution capacity. |
| `registry_hub_solidification_protected_cache_reserved_bytes`, `registry_hub_solidification_protected_cache_limit_bytes` | Cache input bytes reserved by active blob transfer and the configured cap. |
| `registry_hub_download_partial_reserved_bytes`, `registry_hub_download_partial_sessions`, `registry_hub_download_partial_limit_bytes` | Reserved capacity and active sessions for resumable upstream downloads. |
| `registry_hub_s3_replay_memory_bytes`, `registry_hub_s3_replay_disk_bytes`, `registry_hub_s3_replay_active_sources` | Temporary replay memory, disk, and active bodies used by Backend S3 requests; filesystem storage reports zero. |
| `registry_hub_concurrency_slots`, `registry_hub_rejections_total` | Occupied slots and rate or concurrency rejection. |
| `registry_hub_background_unit_duration_seconds` | Time spent in a background processing unit, by work kind and outcome. |
| `registry_hub_background_queue_wait_seconds` | Time from the original source observation to first job claim, including recovery and enqueue delay. |

Gate, partial-download, and replay gauges refresh periodically, currently every 15 seconds. Task, cache, intent, and protection statistics use independent paged sweeps with bounded work units. They publish only after a successful whole sweep; failed rounds retain previously published values. A new round starts after 15 seconds of idle time. Sweep observation times, progress, errors, completeness, and staleness are available in `background.statistics` on the image status endpoint. Aggregates are observations over a scan interval, rather than atomic storage snapshots. Slow scans can leave old gauges in place; Prometheus scrape time does not establish their freshness.

Partial-download bytes are quota reservations, not a scan of stored chunk bytes. After a verified cache commit, requests and solidification checkpoints can succeed before chunk/state cleanup completes. The durable cleanup queue retains session and cache-version boundaries, rechecks the object lease, and releases quota only after temporary data and matching state are removed. Cache expiry preserves inputs while matching download state remains. Orphan reservation reconciliation covers the state-deleted/quota-release-failed window. Inspect `background.queues.download_cleanup` and outstanding quota together; cleanup failures do not imply another upstream fetch is necessary.

Background event labels on `registry_hub_events_total` distinguish enqueue failures, retries, completions, scan failures, and backpressure. Normal unfinished units have the `yield` processing outcome and do not count as failed solidification attempts. Source reconciliation and maintenance expose separate progress and backoff. Entity IDs remain in authenticated details and correlated logs, outside metric labels. See [inventory.md](inventory.md#background-work-management) for retry endpoints and status semantics.

Use Kubernetes or storage-provider metrics for actual PVC, ephemeral-storage, and bucket capacity. The paginated `/api/v1/gc` response reports the current protected cache byte total and reservation count; task records and protection sessions provide per-work details.

Example PromQL for a persistently failed GC gate:

```promql
registry_hub_gc_gate{state=~"failed|failed_unknown"} == 1
```

A reasonable initial alert set covers sustained storage warnings, a failed GC gate, readiness failures, a growing task backlog, and increased `429` or `503` responses. Scope alerts to each instance and allow for expected GC windows. For request metrics, select `status="Too Many Requests"` or `status="Service Unavailable"`.

Metrics use bounded labels. Repository names, tags, digests, tokens, and full URLs are not metric dimensions; use authenticated task queries for object-specific investigation.

## Background performance

Use `registry_hub_background_admission_wait_seconds{kind,result}` for current admission latency. The application records an `admitted` observation when the worker receives a shared or independent permit. `registry_hub_background_scheduler_grants_total{class,urgency}` counts shared scheduler grants by `ordinary` or `cleanup` class and `normal` or `urgent` priority. A provisional selection counts only after external resource acquisition succeeds. `registry_hub_events_total{event="background_notify_completed"}` counts completions acknowledged by the worker. It omits a durable `done` write if archival is interrupted and repair later creates the receipt. Reconcile and deduplicate durable `done` jobs and receipts by job ID for exact completion counts. Queue age, admission time, and handler time describe different intervals.

Object lease wake uses two worker IDs. `object_lease_wake` is the urgent directed lane. `object_lease_wake_fallback` is the ordinary periodic lane. Sum both IDs for aggregate admission, scan, and storage queries after upgrading. Older versions record both lanes as `object_lease_wake` and cannot provide a historical breakdown. Both lanes share one executing page per process.

| Metric | Interpretation |
| --- | --- |
| `registry_hub_object_lease_wake_hints_total{result}` | `accepted` adds a distinct resource to the directed queue. `coalesced` retains the earliest outstanding hint for that resource. `dropped_ingress` and `dropped_capacity` count hints left to durable fallback. |
| `registry_hub_object_lease_wake_events_total{kind,event}` | `page_attempted` begins a storage scan. `page_completed` finishes traversal without a scan or entry error, including empty pages. `transitioned` counts an acknowledged guarded task state write. `stale`, `deferred`, `scan_error`, and `entry_error` identify other outcomes. One page can record multiple entry outcomes. Ordinary scans allow 500 ms per entry within the two-second page budget. Fallback grants can use their page budget for one longer `entry_retry` from the preceding ordinary page. A fallback entry that consumes the remaining page budget or returns an unknown commit is eligible for that retry. The fallback lane serves these retries in order before continuing its scan. Failed attempts leave any surviving durable links available for the next pass. An ambiguous write acknowledgement is excluded from the transition count. |
| `registry_hub_object_lease_wake_oldest_unserved_hint_timestamp_seconds`, `registry_hub_object_lease_wake_hint_to_scan_seconds` | Process-local age of the oldest retained hint before its first scan and the latency from the earliest retained hint to that scan. Zero timestamp means no retained hint is waiting for its first scan. |
| `registry_hub_object_lease_wake_last_successful_fallback_timestamp_seconds` | Timestamp of the last completed fallback page, or zero before the first successful page. |
| `registry_hub_notification_repair_events_total{event}` | `entry` counts job inspections, `index_recovered` counts acknowledged missing-index inserts, `entry_retry` counts longer attempts for a timed-out entry, and `deferred` counts storage errors. Per-slice events are `slice_skipped` (too little unit time), `slice_budget_exhausted` (the unit expired before traversal advanced), `slice_yielded` (more traversal remains), `slice_finished_round` (this slice reached the end without a slice error), `slice_failed`, and `slice_aborted`. Use the round histogram for whole-traversal outcomes. |
| `registry_hub_notification_repair_round_started_timestamp_seconds`, `registry_hub_notification_repair_round_duration_seconds{result}` | Start timestamp and wall time of the local repair traversal, including gaps between slices. Each normal turn finishes the indexed job before attempting repair. The last slice ends the observation before its checkpoint. A resumed traversal measures the local portion. `complete` records a clean traversal, `failed` records a traversal with a repair error or a resumed incomplete checkpoint marked failed, and `aborted` records one that stopped before the end. The timestamp resets to zero on finish or leader exit. |
| `registry_hub_inventory_checkpoint_write_bytes_total{phase}`, `registry_hub_inventory_checkpoint_duration_seconds{phase,result}` | Serialized bytes submitted on outer checkpoint writes, including retries, and duration of the outer update, including claim and takeover. The phase is taken from each write's checkpoint and from the last evaluated checkpoint for update duration. Known phases are `phase_0` through `phase_5`. Other values use `other`. |

A notify permit normally performs indexed lookup and one guarded job step before considering repair. A due repair slice inspects up to 16 entries. Slices start at least 500 ms apart, and the 100 ms soft limit is checked between entries. Each entry also respects the unit deadline and a one-second entry timeout. A local entry timeout leaves the cursor on that job for one two-second attempt on a fresh permit. A still-failing entry is left durable and the cursor advances. After two budget skips, including elapsed units without cursor progress, the next due turn reserves repair first, followed by a lookup turn. A healthy full traversal waits 60 seconds before starting again. Repair errors back off for one second. A recovered due index requests a fresh lookup permit once the current lookup continuation drains. Lookup error backoff and claim retry deadlines still apply. Notify checkpoint error recovery uses at most 100 ms for a job read and probes at most once every 30 seconds per leader. Takeover resumes the saved cursor, repair-only failure state, and any pending longer attempt. Older checkpoints with only a combined scan failure are interpreted conservatively.

Use `time() - metric` with a nonzero timestamp filter to measure current age. Evaluate per process before aggregating. Storage operation queries should include both `queue_poll` and `notify_repair` for notification lookup and repair, and all `lease_*` purposes for lease lifecycle work. For queries spanning the upgrade include the old `lease` purpose. Unknown worker identities still use `other`. See [diagnostics.md](diagnostics.md) for storage metric labels.

## On-demand Go profiling

Profiling is disabled by default. Use the backend image released with this chart, which includes profiling support. To verify a source build, build the backend image from the same commit as the chart and set `backend.image.registry`, `backend.image.repository`, and `backend.image.tag` (or `backend.image.digest`) explicitly to select that image.

Enable profiling in the Helm values and apply the updated release.

```yaml
backend:
  diagnostics:
    profiling:
      enabled: true
      durationSeconds: 10
```

`durationSeconds` defaults to 10 and accepts whole seconds from 1 to 30. Missing profiling settings use their defaults, including on upgrades with `--reuse-values`. Helm can coalesce an explicit `null` into an unset value, which also uses the default. Each authorized GET collects for the configured duration. Requests with a body or query parameters return `400`. The backend returns `409` if the same process is already collecting or serving a profile. Request cancellation or backend shutdown stops the collection. Disabling the feature removes both routes.

Choose the backend Pod handling the work you want to observe and forward its private admin port. Set `NAMESPACE` and `BACKEND_POD` for that Pod:

```sh
kubectl -n "$NAMESPACE" port-forward "pod/$BACKEND_POD" 18081:8081
```

In a second terminal, set `ADMIN_NETRC` to the absolute path of a mode `0600` netrc file with a `machine 127.0.0.1` entry for a Basic credential with `task-admin` permission. See [Security](security.md#generated-admin-credentials) for preparing this file. Bearer credentials with `task-admin` are also supported. An `observe`-only credential receives `403`.

```sh
umask 077
PROFILE_DIR=$(mktemp -d)
cd "$PROFILE_DIR" || exit 1
ADMIN_URL=http://127.0.0.1:18081
curl --fail --silent --show-error --netrc-file "$ADMIN_NETRC" \
  "$ADMIN_URL/debug/pprof/trace" -o registry-hub.trace
curl --fail --silent --show-error --netrc-file "$ADMIN_NETRC" \
  "$ADMIN_URL/debug/pprof/profile" -o registry-hub.cpu.pprof
```

The backend writes each capture to temporary storage with a 64 MiB limit and serves only completed files without caching. If the capture exceeds the limit, the backend stops it, deletes the temporary file, and returns `500` with `PROFILING_TOO_LARGE`. Downloads have a 60-second write deadline and are interrupted on backend shutdown. The trace covers the whole Go process, including concurrent requests and background work. Choose a short capture window during the activity you are investigating.

```sh
umask 077
cd "$PROFILE_DIR" || exit 1
go tool trace -pprof=sched registry-hub.trace > registry-hub.sched.pprof
go tool trace -pprof=sync registry-hub.trace > registry-hub.sync.pprof
go tool trace -pprof=net registry-hub.trace > registry-hub.net.pprof
go tool pprof -top -cum registry-hub.sched.pprof
go tool pprof -top -cum registry-hub.sync.pprof
go tool pprof -top -cum registry-hub.net.pprof
go tool pprof -top -cum registry-hub.cpu.pprof
```

The trace profiles rank stacks by scheduler delay, synchronization blocking, or network blocking. The CPU profile ranks stacks by sampled CPU time. Exact function call counts require separate measurement. Keep downloaded profiles and credentials in protected local storage outside the repository.
