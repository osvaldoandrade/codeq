# Docker Compose Deployments

This directory contains Compose files for running codeQ outside Kubernetes.

## Local Development

Use the source-mounted stack when developing codeQ itself:

```bash
docker compose \
  -f deploy/docker-compose/local-dev/compose.yaml \
  -f deploy/docker-compose/local-dev/compose.override.yaml \
  up -d
```

The local stack starts codeq from source with an embedded Pebble store,
seed data, and optional observability services.

## Single-Node Production

Use the production template for a small server deployment:

```bash
cp deploy/docker-compose/production/.env.example .env.codeq
docker compose --env-file .env.codeq \
  -f deploy/docker-compose/production/compose.yaml \
  up -d
```

Edit `.env.codeq` before production use; the example contains placeholder
issuer URLs and a placeholder webhook secret. `CODEQ_ENV` is `prod` there, so
the server refuses to start while a setting of a real installation is missing.
To check the file without starting the server:

```bash
docker compose --env-file .env.codeq \
  -f deploy/docker-compose/production/compose.yaml \
  run --rm codeq --validate
```

For several nodes in production, use the [Helm chart](../../helm/codeq/README.md),
which runs a Raft cluster of three or five.

## Who reaches the ports

Docker publishes the ports of these stacks on every interface of the machine, so
the server is open to the network the machine is in. To keep a port to the machine,
put the loopback address in front of its entry under `ports` in the Compose file:

```yaml
    ports:
      - "127.0.0.1:${CODEQ_PORT:-8080}:8080"
```

The setting `bindAddr` (`BIND_ADDR`) of the server is not for this, and no stack sets
it. In a container the server has to listen on every interface, as it does without the
setting: Docker sends what arrives at a published port to the address of the
container, and a server on loopback would not hear it.
[The HTTP listener](../config/README.md#the-http-listener) says what the setting is for.
