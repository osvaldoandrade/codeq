# Configuration Examples

`codeq.example.yml` is the canonical file-based configuration example for the
server. It mirrors the environment variables documented in
`docs/14-configuration.md`.

Use it as a starting point for non-containerized deployments:

```bash
cp deploy/config/codeq.example.yml ./codeq.yml
```

For Docker Compose and Helm deployments, prefer the templates under
`deploy/docker-compose` and `helm/codeq`; those paths inject configuration
through environment variables or chart values.

## Settings that widen access

Nothing that widens access is on by default. Each of these is off unless the
file or the environment sets it, and the server logs a warning at startup
while one is on.

| Setting | Environment | What it does when `true` |
|---|---|---|
| `devAllowRoleHeader` | `DEV_ALLOW_ROLE_HEADER` | A request whose token carries no role takes its role from the `X-Role` request header. Any producer token can then act as an administrator of its own tenant. For local development only. |
| `allowProducerAsWorker` | `ALLOW_PRODUCER_AS_WORKER` | Every token that the producer validator accepts can claim the tasks of its tenant. Deprecated, and removed in v0.7.0: give the tokens that work on tasks worker scopes and `eventTypes` instead ([docs/security/scopes.md](../../docs/security/scopes.md)). |

`env` does not turn any of them on. A setup that sends the `X-Role` header,
as `codeq --admin` does, has to set `devAllowRoleHeader: true`, or use a token
that carries the `ADMIN` role or the `codeq:admin` scope.

## Limits

The `limits` block bounds the size of a request body, how far ahead a task may
be scheduled, how long a lease may last and how many items a batch may hold. A
request over a limit is refused. [docs/limits.md](../../docs/limits.md) lists
the settings, their environment variables and their defaults.

Set the same limits on every node of a cluster. To raise a limit, raise it on
every node before a client uses it.

## Outbound policy for callbacks

Clients give the server URLs to call: the `webhook` of a task or a schedule
and the `callbackUrl` of a subscription. The `webhooks` block decides which
destinations are acceptable. The server applies it twice: when a client
registers the URL (a refused destination answers `400`) and when it makes
the call, against the address the host name resolved to at that moment.

| Setting | Environment | Default | Meaning |
|---|---|---|---|
| `webhooks.allowedSchemes` | `WEBHOOKS_ALLOWED_SCHEMES` | `["http", "https"]` | Schemes a destination may use. Only `http` and `https` exist. |
| `webhooks.allowedHosts` | `WEBHOOKS_ALLOWED_HOSTS` | empty (any host) | When not empty, the only hosts a destination may name: an exact host or IP address, or `*.suffix` for every host under a domain (`*.example.com` covers `a.example.com`, not `example.com`). |
| `webhooks.denyPrivateNetworks` | `WEBHOOKS_DENY_PRIVATE_NETWORKS` | `true` | Refuse a destination that is, or resolves to, a loopback, private (RFC 1918), link-local, unique-local, carrier-grade NAT or unspecified address. |

The variables of the two lists take their entries separated by commas.

By default the server calls public addresses only. A host named in
`allowedHosts` is allowed whatever address it has, which is how receivers
inside your network stay reachable: list them, for example
`*.svc.cluster.local`. Once the list is not empty, only listed hosts are
accepted, public ones included. To accept every public host and every internal
one, leave the list empty and set `denyPrivateNetworks: false`.

Three things to know:

- A URL whose host is a name is accepted when it is registered even if the
  name resolves to a private address; the call is then refused, counted in
  `codeq_webhook_deliveries_total{outcome="failure"}` and logged. A result
  callback that is refused is not retried.
- Redirects are held to the same rules as the first request.
- The address check sees what the server connects to. If the server reaches
  the internet through an HTTP proxy (`HTTP_PROXY`, `HTTPS_PROXY`), that is
  the proxy: enforce the destination rules there, and note that a proxy on a
  private address is itself refused while `denyPrivateNetworks` is `true`.

An invalid value in this block stops the server at startup with the name of
the setting, and `--validate` reports it. The development stacks of the
repository and `codeq-pebble.example.yml` set `denyPrivateNetworks: false`,
because their receivers run on the same machine.
