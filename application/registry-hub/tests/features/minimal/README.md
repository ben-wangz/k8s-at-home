# feature-minimal Regression Suite

This directory provides the independent cluster regression entry point for Registry Hub. The test program is a Go module under tests/, separate from the product source in src/. Build outputs go to the user cache and are not included in product images, charts, or release workflows.

This is the feature-minimal scenario. It uses empty Helm values to verify default behavior. Deployable test scenarios are organized as features; each scenario keeps its config.yaml beside its Go code.

coverage.json contains 111 stable baseline identifiers, case and unit-test mappings, and feature-scenario mappings. All 111 entries have acceptance evidence and are classified as complete. Each case.json declares individual checks, and the runner rejects a passing report that lacks check results or evidence.

Product tests named `TestProtectionRecovery*` cover recovery across execution budgets and process takeover, existing reference indexes, checkpoint failure after every work unit, terminal demand deletion with unknown commit, stale fences, reservation cleanup, and remote blob hash checkpoints. They also verify that a failed completion checkpoint is retried after the gate commit and that quiescence honors cancellation. Run them with `go -C application/registry-hub/src test -race ./internal/app -run TestProtectionRecovery -count=1`; `cmd/registry-hub` and storage probe tests cover startup health and preservation of storage error causes. Cluster cases `restart-reuse`, `podman-upstream-pull`, and `feature-backend-s3` exercise restart, actual client, and storage integration paths.

Cache I/O regressions include strict verify-only and consumption byte bounds, cancellation during hashing, descriptor replacement, conditional S3 consumption, SDK retry body accounting, and capability forwarding through the complete observation/recovery/backend production chain. Internal readiness tests require zero payload opens and durable legacy verification. Discovery regressions cover immutable edge reuse, missing protection and edge repair, corrupt optional state, changed limits, shared dependency ancestors, independent platforms, missed hints, and GC epoch invalidation. Run the focused race checks with `go -C application/registry-hub/src test -race ./internal/artifact ./internal/storage/... ./internal/workqueue ./internal/app -run 'TestCache|TestVerifiedCache|TestObservedStore|TestProductionWrapperChain|TestS3Payload|TestS3ConditionalConsumption|TestPayloadClaim|TestReadinessUses|TestCompletedDiscovery|TestDiscoverySnapshot|TestDependencySignal|TestSharedDependency|TestGraphIncremental' -count=1 -timeout 30m`. Large generated fixtures are opt-in; see [Diagnostics](../../../docs/diagnostics.md#refresh-performance-acceptance) for the 64/256/1024 MiB paired measurement command and its limits.

Write-time integrity coverage also exercises stale staging cleanup, optional S3 checksum fallback, full-object multipart SHA-256 evidence, one-time legacy proof upgrade, and real Skopeo rejection of a blob with a wrong digest. Run the storage regression set with `go -C application/registry-hub/src test ./internal/artifact ./internal/storage/... -count=1 -timeout 20m`, the race subset with `go -C application/registry-hub/src test -race ./internal/artifact ./internal/storage/... -run 'Test(Cache|IntegrityReader|PutVerified|Replay|S3Checksum|ChecksumReadback)' -count=1 -timeout 30m`, and the isolated client check with `go -C application/registry-hub/tests test ./features/minimal/cases/podman-upstream-pull -run TestSkopeoRejectsValidlyEncodedBlobWithWrongDigest -count=1 -timeout 3m`.

Download-cleanup regressions require one full cache verification per protected attempt across multiple batches, durable progress, fresh verification on retry/restart, retained quota until completion, and prompt rejection of lost pins, changed cache/session identities, recovery/deletion changes, and stale queue/object fences. Run `go -C application/registry-hub/src test -race ./internal/artifact ./internal/app ./internal/download ./internal/workqueue -run 'TestVerifiedPin|TestDownloadCleanup|TestCommittedCacheSurvivesDownloadCleanup|TestOldCleanupTicket|TestCommittedCleanup|TestRunningCheckpoint' -count=1 -timeout 10m`.

`TestTerminal*` additionally covers ordinary cleanup across short budgets and restart, expiry, missed enqueue repair, shared-demand admission, stale work fences, crash journals, and known-write checkpoint failures. Normal yields must preserve an open gate; unresolved writes must retain protection and recover. `TestRecoveryTrigger*` and `TestRecoveryClaim*` check trigger preservation through takeover and failed barrier writes. `TestProbeCleanup*` checks joined error causes and lifecycle cancellation. `TestProcessRevalidatesStaleDispatchUnderLease` verifies that stale worker dispatch cannot rerun terminal tasks, bypass dependency or capacity waits, or start a scheduled retry early. Run these product regressions with `go -C application/registry-hub/src test -race ./internal/tasks ./internal/app ./internal/storage ./internal/workqueue -run 'TestProcessRevalidates|TestTerminal|TestRecoveryTrigger|TestRecoveryClaim|TestProbe|TestRunningCheckpoint' -count=1`. Cancellation cluster checks already poll for terminal cleanup completion after an accepted cancellation response.

## Run

See [in-cluster acceptance](../../README.md) for dispatch, fixture images, and evidence collection.

## Registered Cases

| ID | Coverage | Execution constraints |
| --- | --- | --- |
| default-render | Deterministic empty-values rendering, paired external-auth validation, and admin/client Service readiness routing | None |
| installation | Initialization Job, default PVCs, Deployment, backend digest, and client Service | default-render |
| initialization-secrets | Internal Registry authentication, TLS, and initialization records | installation |
| initializer-faults | Production initialization command concurrency, errors, certificate checks, and recovery in an isolated Kubernetes API simulator | installation |
| admin-auth | Admin authentication Secret, permissions, and authenticated documentation endpoint | installation |
| rbac-boundary | Initialization Role scope, separation of workload identities, and Registry token settings | installation |
| startup-wait | Init container blocks startup while initialization is pending; Deployment becomes Ready after recovery | installation |
| registry-roundtrip | OCI content upload/read and digest consistency | admin-auth, initialization-secrets |
| image-inventory | Inventory discovery of pushed images, no-change refresh cost, local closure proof, authentication, immutable pagination, and query validation | registry-roundtrip |
| feature-diagnostics | Complete physical accounting, independent registry totals, pagination, and retained reports after restart | registry-roundtrip, image-inventory |
| feature-history-retention | Principal-bound cleanup previews, permission separation, idempotent submission, and terminal operation status | None; run-scoped external admin Secret |
| client-interop | Real Skopeo image and Helm OCI chart round trips | installation |
| restart-reuse | Job recreation, repeated Helm upgrades, Pod restart, release reinstall, and credential stability | registry-roundtrip |
| feature-state-postgres | Bundled PostgreSQL Secret wiring, backend restart persistence, database outage readiness and recovery | upstream-persistence-fixture |
| feature-storage-emptydir | Three emptyDir data volumes, no PVCs, and backend/Distribution restart readiness | installation |
| external-combinations | Automatic/external Secret combinations, cleanup simulation, reuse-values upgrade from old references, and restore to empty values | restart-reuse |
| registry-protocol | Registry protocol basics, error envelopes, HEAD, and listener boundaries | external-combinations |
| routing-paths | Authority-like repository path mapping, isolation, and invalid paths | registry-protocol |
| blob-upload | Upload sessions, chunks, invalid offsets, cancellation, and single-request uploads | registry-protocol |
| blob-mount | Cross-repository blob mount and fallback | blob-upload |
| blob-read | Blob GET, HEAD, Range, and unsatisfiable ranges | blob-upload |
| manifest-validation | OCI/Docker manifest validation, digests, and invalid input | blob-upload |
| tag-publication | Idempotent tags, conflicts, multiple tags, and concurrent publication | manifest-validation |
| tags-pagination | tags/list ordering, pagination, Link headers, and parameter boundaries | tag-publication |
| artifact-roundtrip | Multiple OCI artifacts, multi-architecture indexes, and subject fixtures | manifest-validation |
| referrers-read | Native Referrers, filtering, pagination, and cursors | artifact-roundtrip |
| referrers-lifecycle | Referrer deletion, subject retention, and native collection changes | referrers-read |
| referrers-migration | Successful migration from fallback index to native Referrers using a run-specific Zot fixture | installation |
| delete-semantics | Tag, manifest, and blob deletion; non-cascading semantics | artifact-roundtrip |
| security-defaults | Internal TLS/authentication, NetworkPolicy configuration, and SSRF failure tasks | routing-paths |
| admin-api | Admin authentication, tasks, reconcile, disabled GC, diagnostic API contracts and available storage snapshot pagination | security-defaults, referrers-read |
| artifact-persistence | Persistence of content, referrers, failed tasks, Secrets, records, and PVCs across restart/upgrade | artifact-roundtrip, referrers-read, tag-publication, admin-api |
| dependency-failure | Distribution scale-down, diagnostic Service, backend errors, and recovery | artifact-persistence |
| default-limits | Default request-rate limits for manifests, descriptors, uploads, tags/list, and unauthenticated requests | manifest-validation, tags-pagination |
| observability | JSON logs, Prometheus metrics, low-cardinality labels, and sensitive-data scans | dependency-failure, default-limits, referrers-lifecycle, delete-semantics, image-inventory |
| podman-upstream-pull | Skopeo pulls a pinned image from the NJU GHCR mirror by tag, index digest, and platform manifest digest, then rejects a controlled wrong-digest blob | installation; runs after restart-reuse and upstream-resume when they are in the plan |
| upstream-mirror | Local-first behavior, Docker/OCI media negotiation, upstream error matrix, descriptor.data/urls, nested multi-platform index graphs, original-field solidification, non-recursive subjects, HEAD metadata/cache boundaries, shared digest conflicts, default closure depth, controlled closure/object-byte limits, Range/If-Range, and digest validation | installation |
| upstream-resume | Digest verification, persisted offsets, repeated interruption, timeouts, restart and retry recovery, concurrency, Range fallback, and a real Skopeo pull | upstream-mirror |
| quota-convergence | Cached config/layer convergence with covering capacity occupied and at least 100 unrelated task records; durable scheduling timestamps | installation |
