# feature-minimal Test Environment

Tests use the existing develop namespace in the current Kubernetes context. They do not create a namespace, StorageClass, PV, or cluster-scoped RBAC. Each run has a unique ID, Helm release, and registration ConfigMap. A local process lock and a namespace Lease prevent concurrent changes for the same ID. Tests do not inspect Pods in other namespaces and do not use port-forward.

## Prerequisites

- The active kubeconfig context can access develop and has the namespace-scoped permissions required by the suite.
- The cluster has a default StorageClass that dynamically provisions PVCs. The chart requests 20Gi for backend payloads, 10Gi for SQLite state, 100Gi for Distribution, and 10Gi for the optional bundled PostgreSQL dependency by default. Tests do not reduce these requests or create PVCs manually. The dedicated emptyDir scenario disables the three Registry Hub data PVCs and confirms that none are created.
- Install Go 1.26, Helm, and kubectl. The default scenario uses a Skopeo helper Pod for OCI image operations.
- The workstation can reach the internal registry, the mirror, and the Service ClusterIP assigned to this release. Tests access the Registry and admin API directly through the Service IP and do not start port-forward.
- Cluster nodes can pull the backend, Distribution, NetworkPolicy probe, and VersityGW v1.8.0 images through the container-registry-mirror.internal.home.geekcity.tech:32443 prefix. VersityGW is pinned to manifest-list digest sha256:30292fc2eeacc67a36993b01f7a7a5e3361a19cced0e80c1d71cfa2a4b0a2499. If the probe image is unavailable, set REGISTRY_HUB_TEST_PROBE_IMAGE to a reachable immutable image reference. Nodes must also be able to pull the pinned Skopeo and BusyBox helper images and the source-matched upstream fixture image.

## Check the Environment

From any working directory, run the script to check tools, the current context, namespace-scoped permissions, quota, LimitRange, and registry network access:

    application/registry-hub/tests/features/minimal/environment/scripts/check.sh

The prerequisite check is read-only and does not need access to cluster-scoped StorageClass or PV resources. The installation case verifies that the expected PVCs reach Bound and records the StorageClass assigned by Kubernetes. The installation case also verifies direct access to the Service ClusterIP after deployment.

## Deploy Prebuilt Images

New runs require `--image <repository>@sha256:<digest>`. Build and publish the backend image before starting the runner. Reused runs can use the image recorded in their existing report.

The upstream cases resolve their source-matched fixture from the internal registry at preflight and use its manifest digest for the entire run. A missing source tag fails preflight. The platform input for that tag is `REGISTRY_HUB_TEST_PLATFORM` (defaults to `linux/amd64`).

Image overrides:

- REGISTRY_HUB_TEST_REGISTRY_IMAGE_REPOSITORY (full registry/repository path)
- REGISTRY_HUB_TEST_REGISTRY_IMAGE_DIGEST (optional sha256 digest override for a mirrored Distribution image)
- REGISTRY_HUB_TEST_ZOT_IMAGE (optional immutable image reference for the referrers-migration fixture)

An example Distribution image reference is container-registry-mirror.internal.home.geekcity.tech:32443/docker.io/library/registry. The chart's current default version is used. Do not pre-create admin or internal Registry Secrets. The minimal [config.yaml](../config.yaml) is empty, and the initialization Job generates and persistently reuses the required credentials. Environment values override the backend image registry, repository, and digest, plus the Distribution image registry and repository; set the optional Distribution digest override when the mirrored manifest has a different digest.

The report records `prebuilt-image` mode. The backend image must be pullable by nodes in develop.

## Run and Preserve Failures

Run the full suite:

    application/registry-hub/tests/features/minimal/run.sh run --image <repository>@sha256:<digest>

Each scenario reuses one Skopeo Pod, with fresh storage for each copy. Operation evidence appears under the case output directory in `skopeo-*` folders. `command.json` records the exit code and `stdout.log` and `stderr.log` record the command streams. Failed operations also record `pod.log` and `events.log` before cleanup. The initializer uses separate short-lived Pods and records their process output under the Pod name. The runner removes helper Pods and Secrets by run label even when it preserves a failed backend environment.

The initializer and corrupt-layer control fixture require a callback from develop to the runner. The runner detects its IPv4 address, or uses `REGISTRY_HUB_TEST_CALLBACK_IP` when more than one local IPv4 address is present.

Print the deterministic plan without connecting to the cluster or building an image:

    application/registry-hub/tests/features/minimal/run.sh plan --case restart-reuse

If a case fails, environment creation fails, or the process is interrupted, the suite retains PVCs, fixtures, and the report, but scales release-owned Deployments to zero and waits for their Pods to terminate. The report records `workloadsPaused` or a `pauseError`; lost ownership or an API failure can prevent pausing. Use the same ID to inspect, explicitly resume, or destroy the environment. Reuse redeploys the chart and restores its replicas:

    application/registry-hub/tests/features/minimal/environment/scripts/inspect.sh --id <id>
    application/registry-hub/tests/features/minimal/run.sh run --id <id> --reuse --case <case-id>
    application/registry-hub/tests/features/minimal/environment/scripts/destroy.sh --id <id>

After all selected cases and dependencies pass, the runner uninstalls the release, verifies resource UIDs, and removes this run's PVCs, initialization-generated Secrets/ConfigMaps, and registration. Manual destruction is repeatable. The runner refuses deletion if an object's identity or UID does not match. PVCs created by the PostgreSQL StatefulSet are included in the run ownership set and removed during cleanup. PV reclamation follows the default StorageClass reclaimPolicy; the runner does not delete cluster-scoped PVs.

Before starting a run, the runner destroys failed, interrupted, cleanup-failed, or abandoned in-progress registrations that have been inactive for at least 24 hours and have no valid lease. Activity includes lease renewal and explicit reuse. The requested run ID and intentionally created `environment-ready` environments are excluded. Older registrations fall back to their start time and last lease deadline. Expiry is rechecked while conditionally claiming ownership, so a concurrent renewal or reuse prevents destruction. Local reports and original failure details remain after expiry.

Inspect or invoke the same sweep manually:

    application/registry-hub/tests/features/minimal/run.sh environment prune --older-than 24h --dry-run
    application/registry-hub/tests/features/minimal/run.sh environment prune --older-than 24h

The sweep runs on subsequent test starts or explicit invocation; schedule it when no new runs are expected. SIGKILL, a failed host, and an unavailable API cannot perform immediate pausing. Standalone storage fixture Pods remain available for preserved-volume inspection until destruction.

The external-combinations case creates immutable Secret fixtures under the current run ID to test switching between automatic and external modes before restoring empty configuration. Fixtures carry test-ID and instance labels. Successful cleanup and manual destruction remove them by recorded name and UID.

Reports and per-case output are stored outside the repository. The default path is $HOME/.local/state/registry-hub/feature-minimal/<id>/. If XDG_STATE_HOME is set, its corresponding directory is used. Reports contain Secret-content summaries only and do not store passwords, tokens, or private keys. The test binary is cached under $HOME/.cache/registry-hub/tests/ and is not written into the repository.

## Fixtures and Diagnostics

The cases run serially in dependency order. `restart-reuse` precedes `podman-upstream-pull` because upstream pulls start asynchronous solidification and the restart case must not interrupt an uncertain Distribution write. `client-interop` uses temporary Podman VFS storage, ORAS v1.2.3, and Helm CLIs to test OCI artifact and chart round trips, referrer association, and deletion. `podman-upstream-pull` uses isolated Podman storage for tag, root index digest, and linux/amd64 manifest digest pulls from the NJU GHCR mirror through the client Service. Each case removes its temporary Podman storage afterward. Each fixture repository, digest, task ID, and resource name includes the current run ID; case outputs are passed only to declared consumers.

security-defaults probes TLS and authentication through the internal Registry ClusterIP using the generated CA and Basic credentials. A disposable probe Pod checks valid authentication, invalid authentication, an invalid CA, and an invalid service name. It carries the backend selector label but remains NotReady and is excluded from backend endpoints. Two other disposable Pods test NetworkPolicy: a Pod without the backend selector must be unable to connect, while a Pod with the selector is the positive control. Probe Pods mount only ca.crt; the TLS probe also mounts config.json. They do not mount a private key or use the product ServiceAccount and are removed after the case. Failures retain the release and are not silently skipped. The case also records permanent failure tasks caused by SSRF rejection.

dependency-failure creates a temporary diagnostic ClusterIP Service labeled with the run ID, sets publishNotReadyAddresses=true, and selects only the backend. It scales this run's Registry Deployment to zero, checks healthz, readyz, read/write/delete errors, then restores replicas and deletes the diagnostic Service. The Service exists only while the case runs. On failure, the release and diagnostic state remain available with Deployments paused. To restore manually:

    kubectl -n develop scale deployment/<fullname> deployment/<fullname>-registry --replicas=1
    kubectl -n develop rollout status deployment/<fullname>-registry --timeout=5m
    kubectl -n develop delete service <run-id-diagnostic-service> --ignore-not-found

Failure inspection never scans other namespaces and does not use port-forward. observability reads JSON logs from this run's backend Pod, the admin metrics endpoint, and Helm-rendered output. It checks operation-generated sequences, fixed low-cardinality labels, and Secret redaction. Missing probe conditions, namespace permissions, or direct Service access cause the case to fail and retain the environment; they are never silently skipped.

feature-backend-s3 creates a VersityGW v1.8.0 Pod, ClusterIP Service, immutable random-credential Secret, and separate bucket in develop, all labeled with the run ID. The image is pinned to manifest-list digest sha256:30292fc2eeacc67a36993b01f7a7a5e3361a19cced0e80c1d71cfa2a4b0a2499. The POSIX backend writes to emptyDir. The fixture uses S3 SigV4, HTTP, and path-style addressing. Before deployment it checks bucket creation, conditional create/update, and ETag-based conditional deletion. The workstation and backend Pod access the Service ClusterIP/DNS directly; port-forward is not used. Objects live in emptyDir, so this scenario does not establish persistence across an S3 server restart. Passing runs clean up automatically; failures retain the fixture.

feature-registry-s3 uses the same pinned VersityGW image, with a run-specific service certificate and private CA. It serves a separate bucket over HTTPS using path-style addressing. The chart's registry.storage.s3.caSecret mounts the CA read-only into Distribution and sets SSL_CERT_FILE. The credentials Secret is exposed only to Distribution. The case checks rejection of invalid CA/credentials, OCI blob round trips larger than 10 MiB, object isolation by the Distribution rootDirectory, and object/content reads after restarting the Registry Deployment. Registry S3 does not request a Registry PVC; the backend continues to use its default FileSystem PVC. The workstation connects to the fixture directly by Service ClusterIP and certificate DNS name, without port-forward. VersityGW data is kept in emptyDir and does not establish persistence across object-store Pod restarts.
