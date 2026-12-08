# OpenMausBot

This chart runs one persistent [OpenMausBot](https://github.com/milind-soni/OpenMausBot) workspace with its built-in browser UI. A single Pod runs Caddy and a server image based on upstream OpenMausBot with Claude Code preinstalled. The image build installs Claude Code from the npm `stable` channel by default. The optional Magpie sidecar provides a local model gateway.

## Install and pair

Run these commands from the repository root. A default StorageClass or a pre-created workspace claim supplies the data volume. The shared release workflow builds the server image for its Linux amd64 runner. For arm64 nodes, build the same Containerfile on arm64 and set `server.image` to that image.

When upgrading a release that overrides `server.image`, remove the upstream repository, tag, and digest overrides to use the bundled Claude Code image. To keep an upstream image for OpenAI-compatible use, specify its upstream tag or digest explicitly and set `magpie.claudeCode.enabled=false`.

```sh
helm dependency build application/openmausbot/chart
helm upgrade --install openmausbot application/openmausbot/chart \
  --namespace openmausbot --create-namespace
kubectl -n openmausbot rollout status deployment/openmausbot
```

Forward the Service in one terminal.

```sh
kubectl -n openmausbot port-forward service/openmausbot 8080:80
```

Create a one-time pairing code in another terminal and open the printed link, or enter the code at `http://127.0.0.1:8080/pair`.

```sh
kubectl -n openmausbot exec deployment/openmausbot -c server -- openmausbot pair
```

Select **Magpie (Claude Code)** and one of its listed models if Magpie is enabled. To configure other providers, use **Settings → Connections → Model providers**.

## HTTPS Ingress

Enable `ingress.enabled` and set `ingress.host`, `ingress.tls.secretName`, and `caddy.trustedProxyCIDRs`. Set `ingress.className` if the cluster has multiple Ingress classes. Use the controller's annotations to enable HTTP-to-HTTPS redirection, stream SSE responses, and set upload limits as needed. A certificate can come from an existing TLS Secret or an issuer configured through Ingress annotations.

Use the source addresses of the Ingress proxies as seen by Caddy for `caddy.trustedProxyCIDRs`. The controller must preserve the public host, set `X-Forwarded-Proto: https` for HTTPS requests, and sanitize or safely append its own client address to `X-Forwarded-For`. Caddy resolves the client address from trusted hops and sends a single IP to OpenMausBot for pairing throttling. The public HTTPS host becomes the pairing link's base URL.

If your CNI enforces NetworkPolicy, you can set `networkPolicy.enabled` with `networkPolicy.ingressFrom` containing peers for the Ingress controller. The policy allows those peers to reach Caddy on port 8080. The workspace and gateway TCP listeners bind to Pod loopback.

## Optional SSH access

Set `server.ssh.sshd.enabled=true` to run the SSH container in the workspace Pod. Supply public keys in `server.ssh.sshd.authorizedKeys`, one complete public key per entry. Helm renders the list as `authorized_keys` in a ConfigMap. An init container copies the file to a private directory on an `emptyDir` for OpenSSH's `StrictModes` checks.

```yaml
server:
  ssh:
    sshd:
      enabled: true
      authorizedKeys:
        - "ssh-ed25519 <first-public-key> laptop"
        - "ssh-ed25519 <second-public-key> desktop"
```

To supply an existing Secret, create it in the release namespace with an `authorized_keys` entry containing one key per line. Set `server.ssh.sshd.existingSecret` and keep `server.ssh.sshd.authorizedKeys` empty. Enabled SSH requires exactly one source.

```yaml
server:
  ssh:
    sshd:
      enabled: true
      existingSecret: workspace-ssh-access
```

SSH listens on port 2222 in the Pod. The separate `<fullname>-ssh` ClusterIP Service uses `service.ssh.port`, which defaults to 22. When using NetworkPolicy, configure `networkPolicy.sshIngressFrom` for clients connecting via the Pod network. Kubernetes users with port-forward access can connect through the Service.

```sh
kubectl -n openmausbot port-forward svc/openmausbot-ssh 2222:22
ssh -p 2222 maus@127.0.0.1
```

Run the SSH command in another terminal. SSH shell and SFTP sessions run as `maus` in the SSH container and share the workspace at `/data`. Each authorized key grants workspace administrator access. A custom `server.image` must contain the SSH entry script and OpenSSH when this feature is enabled.

An upgrade that changes inline keys replaces the Pod automatically. The server host key lives at `/data/.openmausbot-ssh/ssh_host_ed25519_key` and follows the workspace PVC across Pod replacements. To remove SSH access, set `server.ssh.sshd.enabled=false` and upgrade the release. Re-enabling SSH on the same claim reuses the host key.

## tmux

Use the bundled server image to start or reattach to a named `tmux` session through Kubernetes.

```sh
kubectl -n openmausbot exec -it deployment/openmausbot -c server -- tmux new-session -A -s workspace
```

Detach with `Ctrl-b` followed by `d`, then rerun the command to reconnect. From an SSH shell, run `tmux new-session -A -s workspace`. The server and SSH containers keep separate sessions. Each session survives a client disconnect and ends when its container restarts.

## Bundled CLI tools

The bundled server image includes `curl`, `git`, `gh`, `jq`, Debian's jq-based `yq`, `less`, `sudo`, `telnet`, `unzip`, `vim`, `skopeo`, `oras`, and `go`. Go is installed in `/usr/local/go` and available on `PATH`, including in SSH sessions. Node.js and npm come from the upstream base image. The image grants `maus` passwordless `sudo` when the runtime permits privilege escalation. The default Helm server and SSH containers block privilege escalation.

## Optional Kubernetes API access

The default values preserve the 0.1.11 Pod configuration. The chart creates no ServiceAccount and the Pod mounts no ServiceAccount token. To use a dedicated ServiceAccount, enable `serviceAccount.create` or supply the name of an existing ServiceAccount in the release namespace.

| Parameter | Description | Default |
| --- | --- | --- |
| `serviceAccount.create` | Create a dedicated ServiceAccount for this release. | `false` |
| `serviceAccount.name` | Name to create or reference. When creating with an empty name, use the chart's generated fullname. | `""` |
| `serviceAccount.annotations` | Annotations on the ServiceAccount created by the chart. | `{}` |
| `serviceAccount.automountToken` | Mount the selected ServiceAccount's token in the Pod. Requires a created or explicitly named ServiceAccount. | `false` |

When `serviceAccount.automountToken` is enabled, Kubernetes mounts the projected token into every container in the Pod, including server, Caddy, and the optional SSH and Magpie containers. Grant only the permissions the workspace needs. Always bind permissions to the dedicated ServiceAccount. Never bind them to the `default` ServiceAccount.

The [read-only `develop` example](docs/develop-rbac-values.yaml) creates a ServiceAccount in the release namespace and uses `extraDeploy` to grant permission to get and list Pods in the existing `develop` namespace. The deployer needs permission to create the Role and RoleBinding there and grant the listed permissions. Choose distinct Role and RoleBinding names if multiple releases use the example.

```sh
helm template openmausbot application/openmausbot/chart --namespace openmausbot \
  -f application/openmausbot/docs/develop-rbac-values.yaml
```

The server Containerfile installs a pinned `kubectl`. To use it, select a `server.image` tag or digest built from this updated Containerfile. Keep the client within one minor version of the Kubernetes API server.

## Outbound SSH credentials

To give OpenMausBot an identity for outbound SSH or Git connections, create a Secret in the release namespace with the private and public key files and reference it in values. The Secret keys default to `id_ed25519` and `id_ed25519.pub`. Set `server.ssh.credentials.privateKeyKey` and `server.ssh.credentials.publicKeyKey` if the Secret uses other key names.

```yaml
server:
  ssh:
    credentials:
      existingSecret: workspace-ssh-identity
```

The server gets two read-only files in its default SSH directory, with mode `0600` for the private key and `0644` for the public key. The workspace PVC continues to hold `known_hosts` and other SSH files. This feature is independent of inbound SSH.

If you previously mounted these two key files through `extraVolumes` and `server.extraVolumeMounts`, remove those entries in the same upgrade that sets `server.ssh.credentials.existingSecret`. Keep the existing workspace PVC.

### Migrating SSH values from chart 0.1.9 or earlier

Move flat `server.ssh` settings or the top-level `ssh` block into `server.ssh.sshd`. Move `server.sshCredentials` into `server.ssh.credentials`. Remove the previous keys from all values sources in the same upgrade and keep the existing Secret names and workspace PVC. For a Helm CLI upgrade that previously reused values, pass the complete migrated values with `--reset-values`.

## Optional magpie gateway

The magpie sidecar runs as a model gateway on Pod loopback. It requires Kubernetes 1.29 or later with native sidecar containers enabled. To enable it, create a Secret in the Helm release namespace from a magpie-generated `providers.json` containing your API-key providers.

```sh
kubectl -n openmausbot create secret generic magpie-providers \
  --from-file=providers.json=/path/to/providers.json \
  --dry-run=client -o yaml | kubectl -n openmausbot apply -f -
```

Set `magpie.enabled=true` and `magpie.providers.existingSecret=magpie-providers`. The Secret key defaults to `providers.json` and can be selected with `magpie.providers.key`. The init container validates the file, copies it to `/config/magpie/providers.json` on the Pod's `emptyDir`, and refreshes eligible providers. OpenMausBot starts after the gateway lists a usable chat model. A failed refresh can be retried during initialization. To troubleshoot a Pod waiting for models, check the `magpie-seed` and `magpie-catalog` container logs. The example values combine HTTPS Ingress with a provider Secret. Replace the hostname, TLS Secret name, and proxy CIDRs before using them. [Example values](chart/examples/https-magpie.yaml)

After model discovery, the `magpie-claude` init container registers **Magpie (Claude Code)** in the OpenMausBot workspace using Magpie's discovered model IDs. The chart leaves workspace default settings and Bot model selections to OpenMausBot and its users. Pod recreation refreshes the registered engine's model list. If the registration fails, check `magpie-catalog` and `magpie-claude` logs. A custom `server.image` can provide `claude` on PATH or set `magpie.claudeCode.enabled=false` to skip registration.

Enable `magpie.openAICompat.enabled` to connect OpenMausBot's built-in OpenAI-compatible engine to the same gateway. The chart sets its URL and key through environment variables, which take precedence over the UI and `envFrom`. Explicit entries in `server.extraEnvVars` take precedence over the chart's values.

Check the gateway and the available model IDs.

```sh
kubectl -n openmausbot exec deployment/openmausbot -c magpie -- magpie healthcheck
kubectl -n openmausbot exec deployment/openmausbot -c server -- \
  curl -fsS http://127.0.0.1:3425/v1/models
kubectl -n openmausbot exec deployment/openmausbot -c server -- openmausbot models --json
```

### Upgrading from chart 0.1.2

If you managed providers through the magpie Web UI, export the API-key `providers.json` from the existing deployment and create the Secret before upgrading. Remove `magpie.web` and `magpie.persistence` from your values. If you need data from the old magpie PVC, back it up before upgrading and check how your GitOps controller prunes resources.

Whenever Kubernetes replaces the Pod, the Secret restores `providers.json` in a fresh `emptyDir`, including any routing groups defined in that file. Runtime edits and other local state, such as OAuth sessions, gateway keys, usage records, and caches, last for one Pod. After upgrading or rotating the Secret, check the available models and make a model request from OpenMausBot.

## Secret rotation

With Stakater Reloader watching the release namespace, set `secretReload.enabled=true`. The chart opts the Deployment into reloads for the referenced inbound authorized-keys Secret, outbound credentials Secret, and Magpie providers Secret used by the enabled features. Updating a watched Secret's data replaces the Pod so its init containers load the new values. The single-replica Deployment uses `Recreate`. Web and SSH access briefly pause during a rollout, and active SSH sessions close. [Reloader annotations](https://docs.stakater.com/reloader/main/reference/annotations.html)

Automatic reload is off by default. To rotate manually, update the Secret and restart the Deployment with `kubectl -n openmausbot rollout restart deployment/openmausbot`.

For Argo CD, install Reloader separately. To watch only the release namespace, install it there with `reloader.watchGlobally: false`. Set `reloader.reloadStrategy: annotations` and configure the OpenMausBot Application to preserve the Pod template annotation during sync. Use the Deployment name and namespace from your release. [Reloader with Argo CD](https://docs.stakater.com/reloader/main/how-to-guides/use-reloader-with-argocd.html) · [Argo CD sync options](https://argo-cd.readthedocs.io/en/stable/user-guide/sync-options/#respect-ignore-differences-configs)

```yaml
spec:
  ignoreDifferences:
    - group: apps
      kind: Deployment
      name: openmausbot
      namespace: openmausbot
      jsonPointers:
        - /spec/template/metadata/annotations/reloader.stakater.com~1last-reloaded-from
  syncPolicy:
    syncOptions:
      - RespectIgnoreDifferences=true
```

## Container environment and browser sandbox

The `server`, `caddy`, and `magpie` sections each accept `extraEnvVars` as a list of Kubernetes environment variables. Use `extraEnvVarsCM` and `extraEnvVarsSecret` to import variables from an existing ConfigMap and Secret in the release namespace. Each section configures its main container. The chart manages `MAGPIE_ADDR`, `XDG_CONFIG_HOME`, and `XDG_CACHE_HOME` for Magpie and its init containers so they use the same gateway and files.

The bundled Chrome uses its own sandbox by default. On nodes where this sandbox cannot start, set the following values to opt in to running Chrome with the container as its primary isolation boundary.

```yaml
server:
  extraEnvVars:
    - name: OMB_BROWSER_SANDBOX
      value: "0"
```

To use Chromium's sandbox with profiles managed on your nodes, select the profiles through `server.securityContext`. Use a seccomp profile override when required by the node configuration. The example values reference node-local profiles for the server container.

```yaml
server:
  securityContext:
    appArmorProfile:
      type: Localhost
      localhostProfile: openmausbot-chrome
    seccompProfile:
      type: Localhost
      localhostProfile: profiles/openmausbot-chrome.json
```

Prepare the referenced profiles on every node eligible to run the Pod. The server container inherits the Pod's `RuntimeDefault` seccomp profile when its own `seccompProfile` is omitted.

## Storage and operations

The workspace PVC mounts at `/data`. Select storage with `global.storageClass` or `server.persistence.storageClass`. To supply an existing claim, set `server.persistence.existingClaim`. The workspace runs as UID/GID 1001, magpie runs as UID/GID 65532, and the Pod uses filesystem group 65532. Ensure the workspace process can write to its claim. Helm retains chart-created claims on uninstall.

Declare additional Kubernetes volumes with `extraVolumes`. Use `server.extraVolumeMounts`, `caddy.extraVolumeMounts`, or `magpie.extraVolumeMounts` to mount them in the corresponding service container. The values accept standard Kubernetes `Volume` and `VolumeMount` entries and support Helm template expressions through Bitnami Common. Referenced Secrets, ConfigMaps, and PVCs must exist in the release namespace.

```yaml
extraVolumes:
  - name: app-settings
    configMap:
      name: app-settings
  - name: app-credentials
    secret:
      secretName: app-credentials
      defaultMode: 0440
  - name: shared-data
    persistentVolumeClaim:
      claimName: shared-data
server:
  extraVolumeMounts:
    - name: app-settings
      mountPath: /etc/app-settings
      readOnly: true
    - name: app-credentials
      mountPath: /var/run/app-credentials
      readOnly: true
    - name: shared-data
      mountPath: /mnt/shared-data
```

Back up the workspace volume and provider Secret before upgrades. After changing an image or Ingress configuration, verify the Pod becomes ready, a paired browser can stream a response, and the same session and workspace data survive a controlled Pod restart.

Chart 0.1.1 defaults to Caddy 2.11.8 so the proxy can start with all Linux capabilities dropped. If your values explicitly pin the Caddy 2.10.2 image or its digest, remove that override when upgrading to use the fixed image.

The chart starts with two concurrent turns and one concurrent bot browser. Tune `server.turnsMaxRunning`, `server.browserMaxRunning`, and component resource settings after observing the actual workload.
