# Configuration Examples

- `codeq.example.yml` is the canonical configuration file of the server.
- `codeq-pebble.example.yml` is a small one for development.

The tests of the repository load both, start a server with each and pass a
task from its producer to its worker. Use one as a starting point for
non-containerized deployments:

```bash
cp deploy/config/codeq.example.yml ./codeq.yml
CODEQ_CONFIG_PATH=./codeq.yml codeq-server --validate
CODEQ_CONFIG_PATH=./codeq.yml codeq-server
```

For Docker Compose, prefer the templates under `deploy/docker-compose`, which
configure the server with environment variables. The
[Helm chart](../../helm/codeq/README.md#configuration) takes the settings of this
file under `config`.

## The file and the environment

The server takes each setting from the first of these that has it:

1. its environment variable; an empty one counts as not set;
2. the file that `CODEQ_CONFIG_PATH` names, if the variable is set;
3. the default.

A variable is named after its setting: `defaultLeaseSeconds` is
`DEFAULT_LEASE_SECONDS`, `raft.selfId` is `RAFT_SELF_ID` and
`storage.reserveBytes` is `STORAGE_RESERVE_BYTES`. The exceptions:

- `env` is `CODEQ_ENV`, because shells use `ENV` for a purpose of their own;
- four settings under `memory` leave the group out: `GO_MEMORY_LIMIT_FRACTION`,
  `PEBBLE_CACHE_BYTES`, `PEBBLE_MEMTABLE_BYTES` and
  `PEBBLE_L0_STOP_WRITES_THRESHOLD`;
- `timezone` has no variable;
- `OTEL_SERVICE_NAME`, `OTEL_EXPORTER_OTLP_ENDPOINT` and
  `OTEL_EXPORTER_OTLP_INSECURE` count when the `TRACING_` variable of the same
  setting is not set.

`raft.peers`, `raft.peerHTTPAddrs` and `raft.peerDialAddrs` are written
`name=value,name=value` in their variables, and `raft.join` and the lists under
`webhooks` `value,value`.

## Checking a configuration

```bash
CODEQ_CONFIG_PATH=./codeq.yml codeq-server --validate
```

Run it with the environment the server will have. A valid configuration is
printed to the standard output, every setting with its effective value, and the
exit status is 0. A `0` under `raft` or `memory` is a value the server works out
when it starts. Secrets are masked: every setting with `token`, `secret`,
`password`, `key` or `authConfig` in its name, except the path of a file such as
`keyFile`, and the user and password in a URL. An invalid one gives one line per
error on the standard error and status 1:

```
[ERROR] ./codeq.yml: line 12: unknown key "raft.selfID"
[ERROR] environment variable RAFT_ENABLED: "on" is not a boolean (true, 1, yes, false, 0 or no)
[ERROR] logLevel "verbose" is not debug, info, warn or error
```

A limit under `rateLimit` with only one of its two numbers, which limits nothing,
is no error. It gives a line that starts with `[WARN]` on the standard error and
changes neither the output nor the status. The server logs the same when it
starts, with the event `codeq_rate_limit_incomplete`.

It makes the checks the server makes at startup, the ones of the auth providers
included, and opens no store and no port. It reads the files of the
[certificates](#certificates) too; one that is missing on this machine, or that has
expired, gives a `[WARN]` line as well. What it accepts can still fail to
start because of the machine or the network: a port in use, also by another
listener of the same server, an address the machine does not have, a directory
the server may not write, or a host name that does not resolve.

The server refuses the same configurations when it starts:

- a key it does not know, also inside `persistenceConfig`;
- a value of the wrong type, a key given twice, a second YAML document;
- a variable that is not the number, the boolean, the JSON or the list its
  setting takes. A boolean is `true`, `1`, `yes`, `false`, `0` or `no`;
- a `CODEQ_CONFIG_PATH` that names no readable file;
- a value it cannot run with, such as `logLevel: verbose`, or a `timezone` or a
  `backoffPolicy` that does not exist.

## persistenceConfig, producerAuthConfig, workerAuthConfig

These three are handed to the storage and to the auth providers as JSON. The
file can hold them as a mapping or as a string with the JSON in it:

```yaml
persistenceConfig:
  path: /var/lib/codeq/pebble
  numShards: 4
```

```yaml
persistenceConfig: '{"path": "/var/lib/codeq/pebble", "numShards": 4}'
```

The variables `PERSISTENCE_CONFIG`, `PRODUCER_AUTH_CONFIG` and
`WORKER_AUTH_CONFIG` hold the JSON, and one that is set replaces the whole block
of the file. In a mapping, quote a token that is a number.

The settings of `persistenceConfig`, which have no variables of their own:

| Setting | Default | Meaning |
|---|---|---|
| `path` | `./codeq-pebble` | The data directory. One process uses it at a time. |
| `numShards` | `1` | How many Pebble stores hold the tasks. |
| `fsyncOnCommit` | `true` with `raft.enabled`, `false` without | Whether a write is on the disk before it is acknowledged. The server logs a warning when it is `false` with Raft. |
| `syncIntervalMs` | `100` | Without `fsyncOnCommit`, how often writes are synced to the disk in the background, in milliseconds. A slow disk is synced less often. `0` turns this off. |

[docs/storage-safety.md](../../docs/storage-safety.md#when-an-acknowledged-write-is-on-the-disk)
says what a crash can take in each mode.

## dev and prod

`env` is `dev`, the default, or `prod`. The server logs the one it runs with
when it starts. In `prod` it refuses to start without:

- `webhookHmacSecret`;
- `workerJwksUrl` and `workerIssuer`, when workers are authenticated by the
  `jwks` provider. They are not needed when `workerAuthProvider` names another
  provider, or when `workerAuthConfig` configures the key set.

## Who signs the tokens of producers

The server has to know this, and does not start without it, in `dev` as little as
in `prod`. One of these says it:

| Setting | When |
|---|---|
| `identityServiceUrl` | The identity provider has its keys at `/v1/.well-known/jwks.json` below this URL, and its tokens name this URL as the issuer. |
| `identityJwksUrl` and `identityIssuer` | Any other identity provider that signs JWTs. |
| `producerAuthProvider` | The tokens are checked in another way: `static` has a fixed one, `multi` asks several providers, and a program can [bring its own](../../examples/custom-auth-plugin.md). `producerAuthConfig` has the settings of the provider. |

The first two also need `identityAudience`, the audience of the tokens. It is
`codeq-producer` for the ones that `codeq auth login` asks for.

## Logs

`logLevel` (`debug`, `info`, `warn` or `error`) and `logFormat` (`json` or
`text`) apply to the log of the server, which goes to the standard output. The
lines about Raft are part of it: their messages begin with `raft:`, and `shard`
says which group they are about. Pebble writes lines of its own to the standard
error, whatever the two settings say. Set `GIN_MODE=debug` to have the HTTP
framework print the list of routes to the standard output when the server starts.

`accessLog: true` (`ACCESS_LOG`) adds a line for every HTTP request, whatever
`logLevel` says. It is off by default.
[docs/observability.md](../../docs/observability.md#access-log) shows one.

## The web console

`console.enabled`, or `CONSOLE_ENABLED`, serves the
[web console](../../docs/console.md) at `/console/` on the port of the API. It is
off unless you set it.

## Settings that widen access

Nothing that widens access is on by default. The one setting for it is off
unless the file or the environment sets it, and the server logs a warning at
startup while it is on.

| Setting | Environment | What it does when `true` |
|---|---|---|
| `devAllowRoleHeader` | `DEV_ALLOW_ROLE_HEADER` | A request whose token carries no role takes its role from the `X-Role` request header. Any producer token can then act as an administrator of its own tenant. For local development only. |

`env` does not turn it on. A setup that sends the `X-Role` header,
as `codeq --admin` does, has to set `devAllowRoleHeader: true`, or use a token
that carries the `ADMIN` role or the `codeq:admin` scope.

## The HTTP listener

The API, the health routes, `GET /metrics` and the [web console](#the-web-console)
share one listener. `port` (`PORT`) is its port, 8080 unless you set it, and
`bindAddr` (`BIND_ADDR`) its address:

| `bindAddr` | Who reaches the listener |
|---|---|
| Not set, the default | Everyone who reaches the machine: the server listens on every interface. `0.0.0.0` and `::` say the same. |
| `127.0.0.1`, or `"::1"` | Only programs on the same machine. |
| Another address of the machine, such as `10.0.0.7` | Whoever reaches that address. |

Set `bindAddr: 127.0.0.1` for a server that you try out on your own machine. Without
it the port is open to the network the machine is in.

The value is an IP address or a host name. An IPv6 address has no brackets, and in the
file it is in quotes, because YAML reads some of them as something else. The server
resolves a name when it starts and listens on one of its addresses, an IPv4 one if
there is any. A value with a port in it, or one that is neither an address nor a name,
stops the start, and `--validate` reports it. An address that the machine does not
have stops the start as well, when the server opens the listener.

Whatever calls the listener from another machine has to reach its address:

- **Probes and metrics.** `/livez`, `/readyz` and `/metrics` have no listener of their
  own. A load balancer or a Prometheus on another machine does not reach a server on
  loopback.
- **The other nodes of a cluster.** They pass writes on to the leader and ask each
  node who it is, at
  [the URL they have for it](../../docs/cluster-operations.md#the-addresses-of-the-nodes),
  from `raft.peerHTTPAddrs` or from `codeq cluster add`. That URL has to lead to the
  listener. No node works out an address from `bindAddr`, and none tells it to another.
- **Containers.** Docker sends what arrives at a published port to the address of the
  container, and Kubernetes its probes and its Services to the address of the pod.
  Leave `bindAddr` out there: the Compose files of the repository do, and the Helm chart
  refuses it. To keep a published port to your machine, say so
  [where it is published](../docker-compose/README.md#who-reaches-the-ports).

The gRPC streams and Raft have listeners of their own, each with its address and its
port in one setting: `workerStreamAddr`, `producerStreamAddr` and `raft.bindAddr`.

## Streams

The gRPC streams of workers and producers are off until `workerStreamAddr` and
`producerStreamAddr` name an address to listen on, such as `:9091` and `:9092`.

In a cluster a node serves streams while it leads a shard. A node that leads none
ends a stream with the error `not_leader` and names the address of the leader. That is
the host of the leader's
[HTTP address](../../docs/cluster-operations.md#the-addresses-of-the-nodes), with the
port of its listener. If your clients cannot use this address, because they come
through a proxy or from a network with other names, give each node its own:

| Setting | Environment | What it is |
|---|---|---|
| `workerStreamAdvertiseAddr` | `WORKER_STREAM_ADVERTISE_ADDR` | `host:port` at which workers reach the listener of this node |
| `producerStreamAdvertiseAddr` | `PRODUCER_STREAM_ADVERTISE_ADDR` | `host:port` at which producers reach the listener of this node |

With TLS on a stream, its [certificate](#certificates) has to be good for the host
that clients are sent to. `GET /version` shows what a node tells the others.

## Certificates

A listener speaks TLS once the `tls` block has a certificate for it. The block
`tls.default` is for every listener that has none of its own:

```yaml
tls:
  default:
    certFile: /etc/codeq/tls/tls.crt
    keyFile: /etc/codeq/tls/tls.key
```

[docs/security/transport.md](../../docs/security/transport.md) lists the settings
and their variables, and says how the nodes of a cluster get theirs.

## Limits

The `limits` block bounds the size of a request body, how far ahead a task may
be scheduled, how long a lease may last, how many items a batch may hold and how
often a schedule may fire. It also has the quotas: how many tasks may wait in one
queue and how many schedules and topics a tenant may have. A request over a limit
is refused.
[docs/limits.md](../../docs/limits.md) lists the settings, their environment
variables and their defaults.

Set the same limits on every node of a cluster. To raise a limit, raise it on
every node before a client uses it.

## Audit trail

`audit.retentionSeconds` is how long the server keeps the record of an
administrative action, 90 days unless you set it.
[docs/audit.md](../../docs/audit.md) describes the trail.

## Shutdown

`shutdown.gracePeriodSeconds` is how long the server takes to stop at most, 30
seconds unless you set it, and two seconds more when its disk does not answer at the
end. Kubernetes, Docker or systemd have to wait at least five seconds longer than the
setting says before they kill it.
[docs/cluster-operations.md](../../docs/cluster-operations.md#stop-a-node) says what
the server does in that time.

## Metrics

The `metrics` block says how much detail `GET /metrics` has.
[docs/observability.md](../../docs/observability.md#series-per-command) lists its
settings.

## Outbound policy for callbacks

Clients give the server URLs to call: the `webhook` of a task or a schedule.
The `webhooks` block decides which destinations are acceptable. The server
applies it twice: when a client registers the URL (a refused destination
answers `400`) and when it makes the call, against the address the host name
resolved to at that moment.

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
  callback that is refused is given up at once. Once you have allowed its
  destination you can [have it sent again](../../docs/callbacks.md#callbacks-that-did-not-arrive).
- Redirects are held to the same rules as the first request.
- The address check sees what the server connects to. If the server reaches
  the internet through an HTTP proxy (`HTTP_PROXY`, `HTTPS_PROXY`), that is
  the proxy: enforce the destination rules there, and note that a proxy on a
  private address is itself refused while `denyPrivateNetworks` is `true`.

An invalid value in this block stops the server at startup with the name of
the setting, and `--validate` reports it. The development stacks of the
repository and `codeq-pebble.example.yml` set `denyPrivateNetworks: false`,
because their receivers run on the same machine.
