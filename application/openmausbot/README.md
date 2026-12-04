# OpenMausBot

This chart runs one persistent [OpenMausBot](https://github.com/milind-soni/OpenMausBot) workspace with its built-in browser UI. A single Pod runs the upstream server and Caddy. The optional magpie sidecar provides a local model gateway.

## Install and pair

Run these commands from the repository root. A default StorageClass or a pre-created workspace claim supplies the data volume.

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

Configure a model provider in **Settings → Connections → Model providers**. Use **Settings → Engines** to install CLI engines when needed.

## HTTPS Ingress

Enable `ingress.enabled` and set `ingress.host`, `ingress.tls.secretName`, and `caddy.trustedProxyCIDRs`. Set `ingress.className` if the cluster has multiple Ingress classes. Use the controller's annotations to enable HTTP-to-HTTPS redirection, stream SSE responses, and set upload limits as needed. A certificate can come from an existing TLS Secret or an issuer configured through Ingress annotations.

Use the source addresses of the Ingress proxies as seen by Caddy for `caddy.trustedProxyCIDRs`. The controller must preserve the public host, set `X-Forwarded-Proto: https` for HTTPS requests, and sanitize or safely append its own client address to `X-Forwarded-For`. Caddy resolves the client address from trusted hops and sends a single IP to OpenMausBot for pairing throttling. The public HTTPS host becomes the pairing link's base URL.

If your CNI enforces NetworkPolicy, you can set `networkPolicy.enabled` with `networkPolicy.ingressFrom` containing peers for the Ingress controller. The policy allows those peers to reach Caddy on port 8080. The workspace and gateway TCP listeners bind to Pod loopback.

## Optional magpie gateway

Set `magpie.enabled=true` to run magpie. To seed API-key providers, create a Secret in the Helm release namespace from a magpie-generated `providers.json`.

```sh
kubectl -n openmausbot create secret generic magpie-providers \
  --from-file=providers.json=/path/to/providers.json \
  --dry-run=client -o yaml | kubectl -n openmausbot apply -f -
```

Set `magpie.providers.existingSecret=magpie-providers`. The init container copies the file to `/config/magpie/providers.json` at Pod startup. After changing the Secret, run `kubectl -n openmausbot rollout restart deployment/openmausbot` to apply it. Leave the Secret value empty to manage providers directly in magpie. The example values combine HTTPS Ingress with a provider Secret. Replace the hostname, TLS Secret name, and proxy CIDRs before using them. [Example values](chart/examples/https-magpie.yaml)

Check the gateway and the available model IDs.

```sh
kubectl -n openmausbot exec deployment/openmausbot -c magpie -- magpie healthcheck
kubectl -n openmausbot exec deployment/openmausbot -c magpie -- \
  curl -fsS http://127.0.0.1:3425/v1/models
```

In OpenMausBot, set the OpenAI-compatible provider's base URL to `http://127.0.0.1:3425/v1`, set the key to `magpie-openmausbot`, and select a model from the catalog. For Claude Code, install the engine in OpenMausBot and add a Claude endpoint at `http://127.0.0.1:3425` using the same key and a model available through the Anthropic Messages API.

To manage magpie in a browser, enable `magpie.web.enabled` and set `magpie.web.existingSecret` to a Secret containing the Web UI key under `magpie.web.key`. Use `kubectl -n openmausbot port-forward deployment/openmausbot 3430:3430` and open magpie's Web UI link through that forward. The Web UI binds to Pod loopback. [magpie Web UI](https://usemagpie.ai/docs/docker#web)

## Storage and operations

The workspace PVC mounts at `/data` and the optional magpie PVC at `/config`. Select storage with `global.storageClass` or the component's `persistence.storageClass`. To manage claims separately, set `server.persistence.existingClaim` or `magpie.persistence.existingClaim`. The workspace runs as UID/GID 1001, magpie runs as UID/GID 65532, and the Pod uses filesystem group 65532. Ensure existing claims grant the corresponding process write access. Helm retains chart-created claims on uninstall.

Back up the workspace and gateway volumes before upgrades. After changing an image or Ingress configuration, verify the Pod becomes ready, a paired browser can stream a response, and the same session and workspace data survive a controlled Pod restart.

Chart 0.1.1 defaults to Caddy 2.11.8 so the proxy can start with all Linux capabilities dropped. If your values explicitly pin the Caddy 2.10.2 image or its digest, remove that override when upgrading to use the fixed image.

The chart starts with two concurrent turns and one concurrent bot browser. Tune `server.turnsMaxRunning`, `server.browserMaxRunning`, and component resource settings after observing the actual workload.
