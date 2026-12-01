# Operations

The backend and Distribution each run as a single instance. Use the private admin endpoint and credentials prepared in [Security](security.md#generated-admin-credentials). Examples below assume `ADMIN_URL` and `ADMIN_NETRC` are set. Request and response schemas are available at the authenticated `/docs` and `/openapi.yaml` endpoints.

## Filesystem inodes and lock protocol upgrades

Monitor free inodes as well as bytes on the filesystem backing the backend PVC (`df -i` and `df -h`). Logical storage inventory excludes filesystem locks and staging files, so its object count is not the volume's inode usage. Current FileSystem storage uses at most 4096 permanent lock files in `.registry-hub-locks`, creating them lazily. Empty object directories are pruned when an exclusive directory lock is available; busy attempts yield and remaining directories can be reclaimed during maintenance.

Earlier versions left a `<key>.lock` file for every mutated key even after its data was deleted. Switching between the legacy protocol and the bounded pool requires stopping every backend writer sharing the root. Upgrade or roll back all writers together, using a stop/start deployment. Overlapping versions cannot safely coordinate mutations. Data keys and contents remain compatible.

With every backend writer stopped, mount the backend PVC in a maintenance environment and inspect the proposed cleanup:

```sh
python3 /absolute/repository/application/registry-hub/scripts/compact-filesystem.py \
  --root /absolute/backend/root
```

Apply the cleanup, then start the selected backend version:

```sh
python3 /absolute/repository/application/registry-hub/scripts/compact-filesystem.py \
  --root /absolute/backend/root --apply --offline
```

Use this tool only on a Registry Hub backend root. It removes empty regular legacy `.lock` files and empty directories, preserves payloads, staging files, symlinks and the permanent pool, and refuses an overlapping root lock from the new implementation. Older writers do not acquire the root lock; `--offline` acknowledges that they have been stopped. Never unlink live pool locks or remove legacy locks while an older writer remains active.

## Solidification tasks

List tasks, then inspect an individual task:

```sh
curl --fail --silent --show-error --netrc-file "$ADMIN_NETRC" \
  "$ADMIN_URL/api/v1/tasks?limit=100"

TASK_ID=replace_with_a_task_id
curl --fail --silent --show-error --netrc-file "$ADMIN_NETRC" \
  "$ADMIN_URL/api/v1/tasks/$TASK_ID"
```

Follow `nextToken` with the `token` query parameter until it is empty, including when a filtered page has no items. Filters include state, authority, repository, digest, and time. For a mirror path such as `docker.io/library/busybox`, the task authority is `docker.io` and its repository is `library/busybox`.

| State | Operator interpretation |
| --- | --- |
| `pending`, `running` | Blob transfer or root/platform discovery and publication is queued or executing. |
| `retry_wait` | A retry is scheduled; inspect `nextAttemptAt` and `errorClass`. |
| `waiting_cache` | A blob task is waiting for a complete verified cache entry. |
| `waiting_dependencies` | Work is waiting for a root scope, GC admission, or another durable dependency. |
| `waiting_capacity` | Work is waiting for Distribution or protected cache capacity; it uses no worker while waiting. |
| `verified_local` | A blob was verified in Distribution. Its platform or root manifest may still need publication. |
| `solidified` | A root's full original content closure and requested reference were published and verified locally. |
| `failed` | Inspect `errorClass` and `retryable`, then fix the cause. |
| `cancelled` | Work stopped safely. Already-published content remains, and any outstanding publication or Referrers duty remains tracked. |
| `repair_pending` | Referrer or publication repair needs completion. |

After fixing a retryable failure:

```sh
curl --fail --silent --show-error --netrc-file "$ADMIN_NETRC" \
  -X POST "$ADMIN_URL/api/v1/tasks/$TASK_ID/retry"
```

To request cancellation of active work:

```sh
curl --fail --silent --show-error --netrc-file "$ADMIN_NETRC" \
  -X POST "$ADMIN_URL/api/v1/tasks/$TASK_ID/cancel"
```

An accepted request is not proof of completion. Read the task again. Cancellation fences new work; an already-sent publication is retained and protection remains until its remote result is known. Permanent failures cannot be retried through this operation, except `capacity_limit` failures, which start a fresh root or blob round after limits are adjusted. Blob retries require the original verified cache input to remain available and return the new round's task ID. A blob task can be verified while its root remains pending on other layers or platforms.

Background cache reconciliation preserves terminal blob rounds and cancellation requests. Retained cache metadata alone cannot reopen a cancelled, failed, or anchored round. A new client request can establish a new round through normal demand admission.

Cancellation, expiry and worker completion enqueue resumable terminal cleanup. Wait for `terminalCleanupComplete=true` before treating task protection as released or retrying a failed task with pending cleanup. Inspect `/api/v1/background/terminal_cleanup?taskID=<taskID>` for its current phase and progress. Ordinary cleanup yields keep the global gate open; GC still respects active sessions and in-flight writes. Shared-demand admission and cancellation share a lock, and a revision check repeats a shared-demand scan when new demand arrives. Cache protection references remain as history records until retention cleanup; the task's completed protection state makes them inactive. Failed enqueueing is repaired from the persisted terminal task.

Workers recheck the persisted task after acquiring its lease. A stale dispatch snapshot cannot rerun a completed task, bypass a dependency or capacity wait, or advance a scheduled retry early.

Solidification proceeds in stages. Blob payloads are uploaded only from complete verified cache entries; background work can discover manifest metadata but does not fetch missing blob payloads. A ready platform manifest can be published by digest independently. Parent indexes and the requested root reference are published after the full original closure is locally available and verified. Cache cleanup follows each blob's durable Distribution verification, subject to active reader and input pins.

Cache activation and readiness inspect verified metadata without reading layer bodies. A ready candidate can fail later if execution detects corruption; neither client delivery nor Distribution upload starts before full payload verification. Legacy or unknown identities use `/api/v1/background/cache_verification` and `/api/v1/workers/cache_verification`. This work and `download_cleanup` share payload worker capacity and the bounded download-finalization budget (300 seconds by default), with job leases covering that budget. Recovery barriers pause both. Retry and backoff remain the standard durable queue policy. Client HEAD retains eager verification. Download cleanup verifies once per attempt, retains its renewable reader pin and object lease, and processes at most 32 batches of 16 entries within that budget. Every batch checks identity and fences and checkpoints progress. A retry or restart verifies again; no verification proof is persisted.

Graph nodes expose the root task `generation`, digest `contentGeneration`, `gcEpoch`, and `localState`. A `verified_present` or `anchored` state is valid only while its content generation and GC epoch match the current records and a corresponding Distribution observation exists; after either value changes, the object must be verified again.

The `backend.solidification` settings bound active root demands, blob intents, new protection sessions, cache inputs held by blob workers, and new unanchored Distribution bytes. Bounded pre-upgrade scopes use a separate grandfathered byte ledger and cannot increase that ledger with new content. `maxProtectedCacheBytes` counts unique blob task inputs reserved during transfer and retry; it is not a cap on all complete cache objects or partial downloads. Waiting tasks release worker slots, and quota waiters are resumed in durable queue-entry order. The GC status endpoint reports active sessions and separate new and grandfathered reservation totals; task records expose each task's `protectedCacheBytes`, wait reason, and session references.

A cached blob associated with an active covering manifest session can resume without another Distribution reservation. Task transitions retain a revision that repairs missed `quota_wake` notifications after restart. Successor notifications coalesce into a durable quota-scan signal. Compensation scans process at most 16 source records per admission, persist candidates and cursors together, and select new-capacity requests in queue order. Protected-cache admission remains independent. Task `quotaWait` diagnostics distinguish capacity, predecessor, recovery, and covered scheduling waits; unknown coverage remains explicit. `protectionAssociatedAt`, `executableAt`, and attempt timestamps distinguish session attachment, wake, and execution.

If startup recovery keeps the GC barrier active, inspect `gate.recoveryReason`, task `recoveryReason`, and GC session fields `remoteOperationKind`, `remoteDigest`, `remoteSubject`, and `recoveryReason`. Recovery reconciles an interrupted write through verified Distribution presence or confirmed repository absence. Confirmed absence permits task retry after recovery completes; it does not mark content solidified or release its session or reservation. The retained session conservatively protects possible unanchored content from GC. Unavailable reads, untrusted misses, missing write identity, and corrupt content keep the recovery barrier active. `legacy_scope_over_limit` means the persisted graph exceeds the configured closure bound; raise `limits.closureBytes` and restart so recovery can derive a bounded legacy reservation. `legacy_uncheckpointed_write` means the old task has no persisted graph or checkpoints. Cancelling that task is safe only while both remain empty and root publication has not started; recovery clears the blocker after the task reaches a terminal state. Other unresolved legacy scopes remain blocked for operator review. Do not run GC while the barrier remains active.

Protection recovery resumes persisted phases and nested cursors after a timeout or backend restart. Inspect `/api/v1/workers/protection_recovery` for durable progress and the next retry. Recovery pauses task workers and mutations of protection source metadata, repairs demand and bidirectional cache indexes, reconciles legacy scopes and terminal tasks, and validates all reservations before completing. Root cleanup precedes blob cleanup so cancellation cannot leave an already-scanned blob unaccounted for. Reservation cleanup uses the complete scan, never a partial page. The recovery checkpoint is bounded to 8 MiB; legacy migration tracks at most 10,000 owners and task scopes and fails closed beyond that bound.

Background writers blocked by recovery report `waiting_dependency` with reason `protection_recovery`, the recovery generation, a dependency-check timestamp, and a link to the recovery worker. Rechecks occur at bounded intervals and resume after the barrier clears. Waiting preserves actual progress and prior failure history without incrementing failure retries or inheriting failure backoff. Real storage failures, uncertain writes, and lease errors retain their existing retry and protection handling.

Inspect `gate.recoveryTrigger` or the recovery worker's `trigger` for the original event and task/work association. Lease takeover preserves these fields. The internal `startup_reconcile` mode and a worker's last error can describe different events from the trigger.

Large interrupted blob writes are verified with bounded Distribution Range reads and a persisted digest state. Manifest and referrer verification retains its original content checks; paginated referrers resume one page at a time. A failed barrier write can be reconciled with a durable open gate only when epoch, executor identity and protection ledgers agree. A genuine durable `failed_unknown` GC state stays closed after protection recovery and still requires the explicit GC recovery procedure. Completion uncertainty is read back before access resumes. Health starts listening before service initialization, and recovery runs after initialization without consuming the startup probe window.

## Upstream Blob downloads

Blob data is downloaded to temporary persistent chunks and becomes readable only after the full size and digest have been verified. If a connection, transfer attempt, or Backend Pod stops, the next attempt resumes from the last committed byte. Upstreams that ignore Range are fetched again from byte zero. Registry clients and ingress controllers can impose shorter request deadlines than the Backend.

The defaults are a 24-hour total Blob transfer budget, a 300-second per-Range attempt limit, a 60-second wait without upstream data, a 300-second maximum salvage budget for interrupted transfers, a 24-hour partial-download retention period, and a 200 GiB aggregate partial-download limit. Normal EOF persistence continues under the active transfer context and does not use the salvage timeout. Salvage is attempted only while the service is running and a fresh ownership check succeeds. Set these optional Backend environment variables through `backend.extraEnvVars`:

```yaml
backend:
  extraEnvVars:
    - name: REGISTRY_HUB_BLOB_TRANSFER_TIMEOUT_SECONDS
      value: "86400"
    - name: REGISTRY_HUB_REQUEST_TIMEOUT_SECONDS
      value: "300"
    - name: REGISTRY_HUB_UPSTREAM_BODY_IDLE_TIMEOUT_SECONDS
      value: "60"
    - name: REGISTRY_HUB_DOWNLOAD_FINALIZE_TIMEOUT_SECONDS
      value: "300"
    - name: REGISTRY_HUB_DOWNLOAD_PARTIAL_TTL_SECONDS
      value: "86400"
    - name: REGISTRY_HUB_DOWNLOAD_MAX_BYTES
      value: "214748364800"
```

While a Blob is being assembled into the complete cache, storage usage can temporarily approach twice the Blob size. The default backend PVC is 20 GiB while the default per-object limit is 100 GiB; size persistent storage for expected concurrent downloads and cache assembly. A cold Blob response waits for verification before returning its first byte, so a client or ingress with a shorter deadline may need to retry. Retrying reuses committed progress when the upstream supports Range.

For Backend S3, PUT request bodies are first copied to a seekable replay source and validated against the declared length. The default per-source in-memory limit is 16 MiB, the aggregate replay memory limit is 64 MiB, and the replay disk limit defaults to the aggregate download byte limit (200 GiB). The chart mounts the replay directory as a temporary `emptyDir`; it is separate from both persistent storage domains. Allow enough Pod ephemeral storage for concurrent replay sources. S3 API calls use the AWS SDK retryer; the SDK can retry eligible network and service errors up to three total attempts by default, subject to the caller deadline and retry quota. Conditional PUT uncertainty is resolved by checking the operation marker, exact object version, length, and digest before reporting success.

## Cleanup and Referrers

Trigger bounded cleanup of expired upload sessions, eligible temporary objects, orphaned storage objects, and old terminal tasks:

```sh
curl --fail --silent --show-error --netrc-file "$ADMIN_NETRC" \
  -X POST "$ADMIN_URL/api/v1/tasks/cleanup"
```

Cleanup respects retention periods and active object protection. It does not delete published Registry content or replace Distribution GC.

For Referrer repair, query `/api/v1/referrers/reconcile` with the logical `repository` and subject digest. Inspect the current set and pending repair state before choosing an action in `/docs`. `replace` and fallback-to-native `migrate` require the complete intended set and `complete=true`. Migration must verify the native set before it becomes authoritative.

## Garbage collection

GC is disabled by default. The [GC configuration](../tests/features/gc/config.yaml) enables it after explicit confirmation that the backend is the only writer. Check that no other process writes Registry content or its storage. The chart disables Distribution upload purging and grants the backend permissions for its GC Jobs.

Query status and start a run:

```sh
curl --fail --silent --show-error --netrc-file "$ADMIN_NETRC" \
  "$ADMIN_URL/api/v1/gc"
curl --fail --silent --show-error --netrc-file "$ADMIN_NETRC" \
  -X POST "$ADMIN_URL/api/v1/gc"
```

The gate refuses GC with HTTP `409` while solidification protection sessions or unresolved recovery state remain. A `GC_BLOCKED` error includes `detail.gate`, the first page of `detail.blockers`, and `detail.nextToken` when more sessions exist; use `GET /api/v1/gc?token=...` to page through the status. Task list and detail responses expose `gcProtectionActive` and current `protectionSessions`, including owner counts, pending operations, cancellation phase, and unresolved remote-write state. `quotaWaitAt`, `quotaWaitReason`, and `quotaWaitBytes` report the queue-entry time, resource, and exact Distribution reservation requested by a task waiting for capacity. Task detail pages graph maps and persisted graph nodes with `graphLimit`, `graphToken`, and `graphNodesToken`; owner IDs default to the first task session and use `ownerSessionID`, `ownerLimit`, and `ownerToken` for paging or selecting another session. The GC endpoint also pages owner IDs with `GET /api/v1/gc?ownersFor=<session-id>&ownerLimit=100` and the returned `ownersNextToken`. After admission GC drains accepted writes, reaches `backend_quiesced`, runs GC, restores access, and returns to `open` after success. Push, delete, and upload writes are blocked while the gate is closed. Reads can continue while Distribution remains available. Kubernetes runs official Distribution GC using the same image and storage configuration as the Registry Pod.

Poll status until the run is `succeeded` and the gate is `open`. A `failed` or `failed_unknown` gate remains closed across backend restarts. Inspect the recorded executor identity and corresponding Job before retrying or recovering. Retry starts another GC run; recovery reconciles the previous executor and restores access when safe. Both requests use `{"confirmedNoExecutor":true}` after confirming no executor remains active; Kubernetes additionally validates recorded Job identity and terminal state.

For Kubernetes, use `/api/v1/gc/retry` for a verified failed Job and `/api/v1/gc/recover` for a verified completed Job. Missing Jobs, altered executor configuration, and uncertain completion can cause refusal; preserve the evidence and closed gate until the execution state is established.

When GC is disabled and the gate is `failed_unknown` but there is no durable GC run record, use `POST /api/v1/gc/reconcile` only after independently confirming that no GC process or Job is active. The request body is `{"confirmedNoExecutor":true}` and requires `gc-admin`. The endpoint probes storage, reloads the durable gate, validates protection sessions and reservation totals, and reopens it with a conditional write. It does not remove protection records. A `409` includes a safe reason; a storage error returns `503` and leaves the gate closed. The endpoint cannot inspect external processes when GC is disabled, so the explicit confirmation must be based on operator review. Do not use it when a run record, executor identity, active protection, recovery barrier, or inconsistent ledger exists.

Do not reopen the gate by editing persistent state or deleting the Job. [Standalone GC](standalone.md#local-gc) uses an explicitly configured executable instead of Kubernetes Jobs.

## Upgrades

Save the current values and back up persistent resources before changing the image or configuration. Keep the release name, namespace, storage identity, and generated Secret references stable. Use a complete reviewed values file:

```sh
REPO_ROOT=/absolute/path/to/k8s-at-home
NAMESPACE=develop
RELEASE=registry-hub
FULLNAME="${RELEASE}-registry-hub"
VALUES_FILE=/absolute/path/to/reviewed-values.yaml

helm upgrade "$RELEASE" "$REPO_ROOT/application/registry-hub/chart" \
  --namespace "$NAMESPACE" --reset-values -f "$VALUES_FILE" \
  --wait --wait-for-jobs --timeout 10m
```

The values file must include every required customization, including the intended backend image. Check Pod readiness, task recovery, and GC state after the upgrade. An internal TLS or authentication change must update both sides consistently. Changing storage mode or bucket does not migrate existing data.

## State database migration

1. Prepare an empty dedicated PostgreSQL database or SQLite volume and set `storage.state.bootstrap: imported`. Keep the same object storage configuration and namespace. Check that the new binary and existing Distribution storage are available for the maintenance window.
2. Pause incoming requests, resolve active GC runs, and stop the Registry Hub backend. Back up the legacy state, payload store, and Distribution content from the same stopped boundary.
3. Run one importer with the backend's environment and volume mounts, including its legacy object storage configuration and the destination database configuration. Mount the legacy filesystem source read-only where possible. For S3, give the migration process list and read access to the legacy prefix.

   ```sh
   /registry-hub migrate-state --offline --timeout=2h
   ```

   The command copies metadata in key order, preserves object versions and timestamps, and validates the destination against an independent source pass. A failed import leaves the destination inactive. Rerun the command with the same source kept offline and destination configuration. Existing rows must match the source exactly. A mismatch requires investigating the source or starting with a new destination database. State records above 64 MiB stop the import.

4. Start the candidate against the verified database. Check readiness, existing tasks and diagnostics, continued lease fencing, and artifact readback before reopening traffic. Keep the old state during the rollback window and while workers may still use pre-cutover S3 continuation tokens. Use database backups from the cutover onwards.
5. Before the candidate starts mutating persisted data, rollback can use the stopped legacy installation. Once state or artifacts have changed, restore a coordinated backup or use a backend that understands the database. Reopening an older database or object-store snapshot by itself can resurrect completed jobs and stale ownership.

## Backup and restore

Back up the following as a consistent set, with writers stopped and no active GC executor:

- Distribution content: its PVC or S3 bucket and root directory.
- Backend payloads: its PVC or S3 prefix, including cache bodies, staging bodies, download chunks and the database binding object for installations initialized with `fresh`.
- Backend state: the legacy payload store, a PostgreSQL backup, or the SQLite directory with its WAL state. Take SQLite file backups with the backend stopped.
- Generated and external Secrets, initialization record ConfigMaps, reviewed Helm values, and image references.

Find generated resources by their instance label:

```sh
kubectl -n "$NAMESPACE" get secrets,configmaps \
  -l "registry-hub.io/instance=${FULLNAME}"
```

Use your storage provider's snapshot or backup tooling and store Secret exports securely. Default generated resources have the `registry-hub.io/managed-by` value `internal-initializer` or `admin-initializer`; external Secrets need their own inventory.

Initialization records bind the generated Secret's UID. Recreating exported Secrets assigns new UIDs, so reapplying old ready records is not a valid restore procedure. For that form of restore, preserve the original secret values in external Secrets and select them through the chart's explicit Secret references described in [Security](security.md#storage-credentials-and-lifecycle). Restore both storage domains before starting workloads, preserve any closed GC gate, and reconcile executor state before admitting writes.

## Uninstall

Finish or stop active work and confirm that no GC executor remains before uninstalling.

```sh
helm uninstall "$RELEASE" --namespace "$NAMESPACE"
```

Helm removes chart-managed resources, including chart-created PVCs. The StorageClass reclaim policy determines what happens to their volumes. Existing claims, external S3 data, and externally managed Secrets are outside the release lifecycle.

Generated Secrets and initialization records survive uninstall because the initialization Job creates them separately. Keep them when reinstalling the same instance. For permanent removal, back up required content, uninstall, then explicitly remove only that instance's retained resources. Regression runs have their own cleanup command in the [test guide](../tests/features/minimal/README.md).
