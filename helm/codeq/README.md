# codeQ Helm Chart

This chart deploys codeQ. Persistence is Pebble, configured as the
persistence provider. The chart does not deploy a separate database.

## Quick install

```bash
helm upgrade --install codeq ./helm/codeq \
  -f ./helm/codeq/values-small.yaml \
  --namespace codeq --create-namespace \
  --set secrets.enabled=true \
  --set secrets.webhookHmacSecret=YOUR_SECRET \
  --set config.env=prod \
  --set config.identityServiceUrl=https://api.storifly.ai \
  --set config.workerJwksUrl=https://your-jwks \
  --set config.workerIssuer=https://issuer
```

## Size profiles

The `codeq install` command emits a values file for `dev`, `small`, `medium`,
or `large`. Every profile persists on Pebble.

Example:

```bash
helm upgrade --install codeq ./helm/codeq \
  -f ./helm/codeq/values-medium.yaml \
  --namespace codeq --create-namespace \
  --set persistence.pebble.enabled=true \
  --set secrets.enabled=true \
  --set secrets.webhookHmacSecret=YOUR_SECRET \
  --set config.env=prod \
  --set config.identityServiceUrl=https://issuer.example.com \
  --set config.workerJwksUrl=https://issuer.example.com/.well-known/jwks.json \
  --set config.workerIssuer=https://issuer.example.com
```

## Persistence

CodeQ persists on Pebble. The chart mounts `persistence.pebble.path` from a PVC when `persistence.pebble.enabled` is true.

Helm keeps the volume claims, `codeq-pebble` with the tasks and
`codeq-artifacts`, when you uninstall the release. An install under the same
name and in the same namespace finds its tasks again. To delete them for good,
delete the claims of the release, here one with the name `codeq`:

```bash
kubectl delete pvc -n codeq -l app.kubernetes.io/instance=codeq
```

## Probes

The liveness probe calls `GET /livez` and the readiness probe calls
`GET /readyz`. Both need a server image that serves them: releases up to
0.5.15 do not, and a pod running one of those never becomes ready. Set
`image.tag` accordingly.

## Configuration

The values under `config`, and `persistence.pebble.path`, are the configuration
file of the server. The chart renders them into a ConfigMap, mounts it at
`/app/etc/scheduler-api.yaml` and points `CODEQ_CONFIG_PATH` there. A change to
one of them restarts the pods. For a setting that has no value here, set its
environment variable in `extraEnv`; a variable wins over the file.

- The file needs a server of v0.6.0 or later. An older one stops at
  `persistenceConfig`, so set `image.tag` accordingly.
- The server listens on `config.port`. Keep `service.targetPort` equal to it.
- `config.env` is `dev` unless you set it. In `prod` the server refuses to start
  without `config.workerJwksUrl`, `config.workerIssuer` and
  `secrets.webhookHmacSecret`.
- The server posts webhooks and callbacks to public addresses only. If your
  receivers run in the cluster, list them in `extraEnv`, for example
  `WEBHOOKS_ALLOWED_HOSTS` with the value `*.svc.cluster.local`.

To see what a release would run with before you install it, give the rendered
file to `codeq-server --validate`. With `secrets.enabled` the webhook secret is
not in the file, because it reaches the server through a variable; set
`WEBHOOK_HMAC_SECRET` for the check too.

```bash
helm template codeq ./helm/codeq -f my-values.yaml --show-only templates/configmap.yaml \
  | yq '.data["scheduler-api.yaml"]' > codeq.yml
CODEQ_CONFIG_PATH=./codeq.yml codeq-server --validate
```

## Console wizard

The CLI can generate a Docker or Helm installation bundle:

```bash
codeq install
```

For a non-interactive Kubernetes plan:

```bash
codeq install \
  --target kubernetes \
  --size medium \
  --namespace codeq \
  --identity-service-url https://issuer.example.com \
  --worker-jwks-url https://issuer.example.com/.well-known/jwks.json \
  --worker-issuer https://issuer.example.com
```

## Values

Key values:

- `image.repository`, `image.tag`: codeQ image
- `persistence.pebble.path`: Pebble data directory inside the pod
- `config.env`: `dev` or `prod`
- `config.identityServiceUrl`: Tikti base URL / issuer (used to derive `identityJwksUrl` by default)
- `config.identityAudience`: audience of the producer tokens
- `config.workerJwksUrl`, `config.workerIssuer`: required for worker JWT validation
- `secrets.enabled`: enable Secret for `webhookHmacSecret` (and legacy `identityServiceApiKey`)
- `persistence.pebble.enabled`: persist the Pebble directory on a PVC

See `values.yaml` for the complete list.
