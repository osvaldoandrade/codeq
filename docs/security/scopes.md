# Scopes

Two things in a token decide what it may do. The tenant says whose queues,
tasks and schedules it works on. The scopes say which routes it may call. This
page lists every scope and the routes it opens.

A JWT carries its scopes in the claim `scope`, as one string with spaces
between them. The static provider takes them from the list `scopes` of its
configuration, and a [custom provider](../../examples/custom-auth-plugin.md)
from `Claims.Scopes`. A token may carry several.

A valid token without the scope that a route asks for gets `403 forbidden`, and
the message names the scope.

## Creating and reading tasks

These routes need a valid token and no scope. A token reads only the tasks of
its own tenant.

- `POST /v1/codeq/tasks`
- `POST /v1/codeq/tasks/batch`
- `GET /v1/codeq/tasks/{id}`
- `GET /v1/codeq/tasks/{id}/result`
- `GET /v1/codeq/raft/status`

The producer stream needs no scope either. The token of the
[topic controller](#administration) is the exception: it opens none of these
routes and neither of the two streams.

## Administration

Each scope opens one group of routes, for the tenant of the token. Give a
service the ones it needs: a service that manages schedules needs
`codeq:schedules:manage` and nothing else.

| Scope | Routes |
|---|---|
| `codeq:schedules:manage` | `PUT /v1/codeq/admin/schedules/{name}`<br>`GET /v1/codeq/admin/schedules/{name}`<br>`GET /v1/codeq/admin/schedules`<br>`DELETE /v1/codeq/admin/schedules/{name}` |
| `codeq:queues:read` | `GET /v1/codeq/admin/queues`<br>`GET /v1/codeq/admin/queues/{command}`<br>`GET /v1/codeq/admin/queues/{command}/tasks` |
| `codeq:queues:manage` | None yet. Reserved for pausing, resuming and purging a queue. |
| `codeq:dlq:manage` | `POST /v1/codeq/admin/tasks/{id}/requeue`<br>`DELETE /v1/codeq/admin/tasks/{id}`<br>`POST /v1/codeq/admin/queues/{command}/dlq/requeue`<br>`POST /v1/codeq/admin/tasks/cleanup` |
| `codeq:tasks:cancel` | None yet. Reserved for canceling a task. |
| `codeq:topics:manage` | `PUT /v1/codeq/admin/topics/{topicName}`<br>`GET /v1/codeq/admin/topics/{topicName}`<br>`DELETE /v1/codeq/admin/topics/{topicName}`<br>`GET /v1/codeq/admin/queues/{command}` |
| `codeq:operator` | `GET /v1/codeq/admin/queues?allTenants=true` |

`codeq:admin` opens every route of this table except the ones of
`codeq:operator`. The claim `role` with the value `ADMIN` does the same.

`codeq:topics:manage` is reserved for the topic controller of the platform. A
token that carries it may carry no other scope and no `eventTypes`, and an
external authority confirms each of its requests
([platform topic authority](../platform-topic-authority.md)). To manage topics
with any other token, use `codeq:admin`.

### The operator of an installation

`codeq:operator` opens what reaches across tenants. Nothing includes it, not
even `codeq:admin`, so the administrator of a tenant never sees another tenant.
Give it only to the people and the tools that run the installation. It opens
nothing for a single tenant: a token that also has to look at the queues of its
own tenant needs `codeq:queues:read` too.

```bash
curl 'http://localhost:8080/v1/codeq/admin/queues?allTenants=true' \
  -H 'Authorization: Bearer <operator-token>'
```

```json
{"codeq:q:render:acme:pending:0": 12, "codeq:q:render:globex:dlq": 1}
```

A key has the command, the tenant and the queue, and for ready tasks the
priority. Tasks stored without a tenant have a key without one. The server
reads every queue entry it stores to answer, so do not poll this often. Without
`codeq:operator` the parameter is refused with `403`, and with a value other
than `true` or `false` with `400`.

## Working on tasks

A worker needs one scope for each operation it uses. The worker stream asks for
the same scopes, by message.

| Scope | Routes | On the stream |
|---|---|---|
| `codeq:claim` | `POST /v1/codeq/tasks/claim`<br>`POST /v1/codeq/tasks/claim/batch` | `Ready` |
| `codeq:heartbeat` | `POST /v1/codeq/tasks/{id}/heartbeat`<br>`POST /v1/codeq/tasks/{id}/progress` | `Heartbeat` |
| `codeq:abandon` | `POST /v1/codeq/tasks/{id}/abandon` | `Abandon` |
| `codeq:nack` | `POST /v1/codeq/tasks/{id}/nack`<br>`POST /v1/codeq/tasks/{id}/defer` | `Nack`, `Defer` |
| `codeq:result` | `POST /v1/codeq/tasks/{id}/result`<br>`POST /v1/codeq/tasks/batch/results` | `Result`, `ResultBatch` |
| `codeq:subscribe` | `POST /v1/codeq/workers/subscriptions`<br>`POST /v1/codeq/workers/subscriptions/{id}/heartbeat` | |

Besides its scopes, a worker token needs two things:

- A command grant: the claim `eventTypes`, a list of the commands it may claim.
  `*` stands for every command except the reserved ones that start with `cf-`,
  which have to be named. A blank entry grants nothing.
- A subject: the claim `sub`. A lease belongs to a worker inside a tenant, and
  over HTTP the subject is that worker. On the stream, `worker_id` in `Hello`
  can name the worker instead.

A token without a grant, without any worker scope or without a subject is
refused on these routes, and a stream whose `Hello` and token name no worker
does not open.

### The commands of a claim

A claim is for the commands it names in `commands`. One without any is for the
commands that the grant lists.

With `*` in the grant, a claim without commands is for `GENERATE_MASTER` and
`GENERATE_CREATIVE`, whatever else the grant lists. That is deprecated. From
v0.7.0 such a claim is for the commands listed next to `*`, and gets
`400 invalid_request` when there are none. Name the commands in each claim now, or
list them in place of `*`. Until then the server logs a warning about these
claims, at most once an hour for each tenant, with the event
`codeq_deprecated_claim`.

### One token that creates and works

A token that carries all of this may work, whatever its audience and whether the
producer or the worker validator accepts it. With these claims, next to `iat`
and `exp`, the token of a producer creates tasks, works on one command and
manages the schedules of its tenant:

```json
{
  "iss": "https://issuer.example.com",
  "aud": "codeq-producer",
  "sub": "billing-service",
  "tid": "acme",
  "scope": "codeq:claim codeq:heartbeat codeq:nack codeq:result codeq:schedules:manage",
  "eventTypes": ["invoice.send"]
}
```

Two things to know about such a token:

- `eventTypes` counts in both directions. A reserved `cf-` command in the list
  may be created, and claimed too once the token has the scopes of a worker.
- Over HTTP, processes that share a token are one worker and can finish each
  other's tasks.

## `allowProducerAsWorker` is deprecated

`allowProducerAsWorker` (`ALLOW_PRODUCER_AS_WORKER` in the environment) lets
every token that the producer validator accepts claim every command of its
tenant but the reserved ones. It is one switch for the whole installation.
v0.7.0 removes it. Until then it works as before, and a server that has it on
logs one warning when it starts, with the event `codeq_deprecated_setting`.

To do without it:

1. Issue the tokens that work on tasks with the worker scopes they use and with
   `eventTypes`.
2. Set `allowProducerAsWorker` to `false`, or delete it. The worker routes and the
   worker stream then refuse every producer token that does not carry both.

While the setting is on it adds to what a token carries, so a scope that is
missing shows only once it is off. Try the change in a test installation first.

## Binding-scoped tokens

A binding-scoped token ([ADR 0003](../adr/0003-binding-scoped-tokens.md)) gives
one workload one topic. Its scopes are fixed: `codeq:publish` alone to create
tasks, or the worker scopes but `codeq:subscribe` to work on them. No scope of
this page widens it, and neither does `allowProducerAsWorker`. A binding-scoped
token that carries another scope, and a token with `codeq:publish` that is not
binding-scoped, get `403 binding_scope_denied`.

## Upgrading a cluster

The scopes for one group of routes, `codeq:operator` and tokens that create and
work are new in v0.6.0. Upgrade every node before you issue such tokens. An older
node refuses them, a follower may forward a request to a leader that has not
been upgraded, and an older node ignores `allTenants=true` and answers for the
tenant of the token.
