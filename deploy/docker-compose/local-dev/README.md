# Local Development Compose

This stack runs codeQ from the repository source with hot reload.

```bash
docker compose \
  -f deploy/docker-compose/local-dev/compose.yaml \
  -f deploy/docker-compose/local-dev/compose.override.yaml \
  up -d
```

The [web console](../../../docs/console.md) is at `http://localhost:8080/console/`.
Sign in with `dev-token`.

Optional observability:

```bash
docker compose \
  -f deploy/docker-compose/local-dev/compose.yaml \
  -f deploy/docker-compose/local-dev/compose.override.yaml \
  --profile obs up -d
```

This adds Prometheus on http://localhost:9090 with the alert rules of
[`deploy/observability`](../../observability), Grafana on http://localhost:3000
(`admin`, `admin`) with the codeQ dashboard, and Jaeger on http://localhost:16686.
[docs/observability.md](../../../docs/observability.md) explains the alerts and the
metrics.

Load testing:

```bash
docker compose \
  -f deploy/docker-compose/local-dev/compose.yaml \
  -f deploy/docker-compose/local-dev/compose.override.yaml \
  --profile loadtest run --rm k6 run /scripts/01_sustained_throughput.js
```
