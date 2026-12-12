# Registry Hub acceptance

Run acceptance cases exclusively in `develop`. Dispatch prepares Helm releases, submits Pods, and reads their termination messages. The runner Pod executes the cases and hosts any in-process mock API. Run pure Go unit tests locally with `go test ./...`.

Run the product Go tests from the repository root after building the chart dependencies:

```sh
helm dependency build application/registry-hub/chart
go -C application/registry-hub/src test -count=1 -timeout=15m ./...
```

CI gives the product suite 15 minutes per package. Filesystem-backed inventory and task tests perform durable writes and can take several minutes on shared storage.

## Images and permissions

From this directory, submit `./runner/build.sh HEAD` to build the runner from the selected commit. The Job publishes `registry-hub/case-runner:dev-<commit-prefix>` in the internal registry. Prestage the pinned Chart dependencies in `../chart/charts/` before submitting. The Job uses `https://goproxy.cn` for public Go modules by default and verifies the recorded module checksums. Set `GOPROXY` when submitting if the cluster uses another module proxy. The Job reports the published digest in `containerimage.digest` in its termination message. Confirm the manifest's `org.opencontainers.image.revision` annotation and use the published reference with `@sha256:`. Apply `runner/rbac.yaml` in `develop` once for the runner identity.

## Dispatch

```sh
go build -o /tmp/rh-dispatch ./dispatch
/tmp/rh-dispatch run --id smoke-ok --scenario runner-smoke --runner-image "$RUNNER" --retain-success
/tmp/rh-dispatch run --id min-gc --scenario feature-minimal --scenario feature-gc \
  --runner-image "$RUNNER" --image "$BACKEND"
```

`RUNNER` and `BACKEND` are digest-pinned image references. The runner revision defaults to the checkout commit. Use `--case` repeatedly to select cases within a single scenario. The dispatcher includes their dependencies. Dispatch resolves source-matched fixture digests before creating a round. Use `--upstream-fixture-image` or `--state-fixture-image` to assert an expected digest. Dispatch verifies each supplied digest against the registry manifest for the current source and target platform. An unavailable or mismatched fixture blocks the run with exit `2` and prints its build command.

Build the fixtures from a committed checkout with the `develop` context selected:

```sh
application/registry-hub/tests/features/upstream-auth-transport/fixture-image/build.sh
application/registry-hub/tests/internal/statefixture/build.sh
```

The Jobs publish `source-<sha256>` tags. Set `REGISTRY_HUB_TEST_PLATFORM` consistently for building and dispatching (default `linux/amd64`). The state fixture build honors `GOPROXY`. Dispatch forwards non-empty `REGISTRY_HUB_TEST_ZOT_IMAGE`, `REGISTRY_HUB_TEST_PROBE_IMAGE`, `REGISTRY_HUB_TEST_PLATFORM`, `REGISTRY_HUB_TEST_REGISTRY_IMAGE_REPOSITORY`, and `REGISTRY_HUB_TEST_REGISTRY_IMAGE_DIGEST` to the runner Pod.

Before starting the next scenario in a round, dispatch scales the passed scenario's Helm release Deployments and StatefulSets to zero, waits for their Pods to exit, and removes its active fixture helper Pods. The terminal runner Pod, prepared ConfigMap, PVCs, and Helm release stay until round cleanup. Failed and blocked scenarios retain their resources.

Use `env-prep --id <run-id> --scenario <scenario> --image "$BACKEND"` to prepare the Helm release separately, then invoke `run --prepared --id <run-id>` with the same scenario and runner image. Use the compiled binary to observe all three exit codes. A round exits `0` if every selected scenario passes, `1` on an assertion failure, and `2` when environment blockers prevent a complete result. Independent scenarios continue after an environment block.

`--pull-timeout` (default 15 minutes) sets the startup warning threshold. Dispatch reports the observed scheduling or container state at this threshold and can still accept a late start. The overall Pod wait remains bounded by `--pull-timeout` plus the case budget plus 620 seconds. Dispatch validates the runner container's termination message as soon as the container exits, even if Kubernetes has yet to publish a terminal Pod phase.

For the runner image, `InvalidImageName` blocks the scenario immediately. `ErrImagePull` and `ImagePullBackOff` block it immediately when the message clearly reports a missing manifest or access denial, including HTTP 401, 403, or 404. Dispatch recognizes numeric codes only in explicit status context such as `HTTP status code: 404`, `status: 403`, `returned 401`, or a known runtime status error. Numeric fields such as `Content-Length: 404` do not affect classification. If the message also reports a transient failure such as HTTP 408, 429, or 5xx, a timeout, rate limiting, or EOF, dispatch continues polling within the same deadline. Bare backoff and unrecognized pull errors also stay on that bounded wait path.

## Evidence and cleanup

```sh
kubectl -n develop get pod rh-case-runner-smoke-ok \
  -o jsonpath='{.status.containerStatuses[0].state.terminated.message}'
kubectl -n develop logs rh-case-runner-smoke-ok
kubectl -n develop get pod -l rh-test-run=smoke-ok
/tmp/rh-dispatch cleanup --run smoke-ok
```

The JSON termination message carries run and image identity, exit code, case totals, and the evidence selector. The runner writes its full `run.json` to stdout. Collect detailed evidence from Kubernetes while the objects exist. Successful rounds clean up after collection of the termination messages. `runner-smoke --retain-success` keeps a successful smoke Pod for manual contract verification. Failed and blocked rounds retain evidence until the next dispatch step-0 or explicit `cleanup --run`. Cleanup logs the deleted objects. Keep active rounds out of cleanup. Allow enough time to inspect evidence before starting the next round.

Step-0 recovery shares one 12-minute budget across discovery and cleanup of all finished rounds. End-of-round and explicit cleanup each have a 12-minute budget that includes the initial lookup and any fallback discovery. After Helm uninstall, cleanup rechecks the release's Pods for up to 90 seconds within the remaining budget to allow for asynchronous Pod deletion. All three cleanup paths honor SIGINT and SIGTERM. A canceled run or failed `env-prep` gets up to 8 seconds to mark its round finished for later cleanup. A cleanup interrupted by a signal or deadline returns exit `2`. Retry with `cleanup --run <round-id>` once Kubernetes is reachable. If the marker update failed, verify the round is no longer active before attempting recovery.

Cancellation stops the direct `kubectl` or Helm subprocess. The subprocess pipe wait is bounded, but cancellation does not terminate arbitrary descendants. For a hard stop during full regression, supervise the dispatch process group and check for leftover processes after the run.

Use `--inject-failure` with `runner-smoke` to verify failure retention. The smoke case verifies the pinned Helm and ORAS versions, then starts a test Pod that contacts the in-process mock without a Registry Hub deployment.
