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

## What a token says

One route tells the holder of a token what the server reads in it:

- `GET /v1/codeq/whoami`

```bash
curl http://localhost:8080/v1/codeq/whoami -H 'Authorization: Bearer <token>'
```

```json
{"subject":"ana","tenantId":"acme","role":"ADMIN","scopes":["codeq:operator"],"eventTypes":[],"expiresAt":"2026-12-25T15:00:00Z"}
```

It answers every valid token, the one of the [topic controller](#administration)
and a [binding-scoped](#binding-scoped-tokens) one included, and repeats what is
in the token and nothing else. What the scopes open is on this page. `role` is in
upper case, `email` is there when the token has one, and a token that does not end
has no `expiresAt`. When the providers of the producers and of the workers both
accept a token, the answer is what the one of the producers reads in it, because
the administrative routes go by that one.

## Creating, reading and canceling tasks

These routes need a valid token and no scope. A token reads and cancels only
tasks of its own tenant.

- `POST /v1/codeq/tasks`
- `POST /v1/codeq/tasks/batch`
- `POST /v1/codeq/topics/{topicName}/publish`
- `POST /v1/codeq/tasks/{id}/cancel`
- `GET /v1/codeq/tasks/{id}`
- `GET /v1/codeq/tasks/{id}/result`
- `GET /v1/codeq/raft/status`

A token that may create tasks may [publish](../subscriptions.md#publishing) to
the topics of its tenant. The name of a topic counts as a command here: one that
starts with `cf-` takes a token that names the topic in `eventTypes`. A
binding-scoped token cannot publish.

A token may cancel what it may create. A task of a reserved `cf-` command takes a
token that names the command in `eventTypes`, or one with `codeq:tasks:cancel`;
any other gets `403 event_type_not_allowed`.

The producer stream needs no scope either, and a `CancelTask` on it follows the
same rule. The token of the [topic controller](#administration) is the exception:
it opens none of these routes and neither of the two streams.

## Administration

Each scope opens one group of routes, for the tenant of the token. Give a
service the ones it needs: a service that manages schedules needs
`codeq:schedules:manage` and nothing else.

| Scope | Routes |
|---|---|
| `codeq:schedules:manage` | `PUT /v1/codeq/admin/schedules/{name}`<br>`GET /v1/codeq/admin/schedules/{name}`<br>`GET /v1/codeq/admin/schedules`<br>`DELETE /v1/codeq/admin/schedules/{name}`<br>`POST /v1/codeq/admin/schedules/{name}/run` |
| `codeq:queues:read` | `GET /v1/codeq/admin/queues`<br>`GET /v1/codeq/admin/queues/{command}`<br>`GET /v1/codeq/admin/queues/{command}/tasks`<br>`GET /v1/codeq/admin/topics/{topicName}`<br>`GET /v1/codeq/admin/topics`<br>`GET /v1/codeq/admin/topics/{topicName}/subscriptions`<br>`GET /v1/codeq/admin/topics/{topicName}/subscriptions/{name}`<br>`GET /v1/codeq/admin/audit` |
| `codeq:queues:manage` | `POST /v1/codeq/admin/queues/{command}/pause`<br>`POST /v1/codeq/admin/queues/{command}/resume`<br>`POST /v1/codeq/admin/queues/{command}/purge`<br>`DELETE /v1/codeq/admin/topics/{topicName}/subscriptions/{name}?purge=true`, on top of `codeq:topics:manage` |
| `codeq:dlq:manage` | `POST /v1/codeq/admin/tasks/{id}/requeue`<br>`DELETE /v1/codeq/admin/tasks/{id}`<br>`POST /v1/codeq/admin/queues/{command}/dlq/requeue`<br>`POST /v1/codeq/admin/tasks/cleanup`<br>`GET /v1/codeq/admin/callbacks`<br>`POST /v1/codeq/admin/callbacks/{id}/redeliver` |
| `codeq:tasks:cancel` | `POST /v1/codeq/tasks/{id}/cancel`, also for the tasks the token may not create |
| `codeq:topics:manage` | `PUT /v1/codeq/admin/topics/{topicName}`<br>`GET /v1/codeq/admin/topics/{topicName}`<br>`GET /v1/codeq/admin/topics`<br>`DELETE /v1/codeq/admin/topics/{topicName}`<br>`GET /v1/codeq/admin/topics/{topicName}/subscriptions`<br>`PUT /v1/codeq/admin/topics/{topicName}/subscriptions/{name}`<br>`GET /v1/codeq/admin/topics/{topicName}/subscriptions/{name}`<br>`DELETE /v1/codeq/admin/topics/{topicName}/subscriptions/{name}`<br>`GET /v1/codeq/admin/queues/{command}` |
| `codeq:operator` | `GET /v1/codeq/admin/queues?allTenants=true`<br>`GET /v1/codeq/admin/audit?allTenants=true`<br>`POST /v1/codeq/admin/cluster/backup`<br>`GET /v1/codeq/admin/cluster/members`<br>`POST /v1/codeq/admin/cluster/members`<br>`DELETE /v1/codeq/admin/cluster/members/{id}`<br>`POST /v1/codeq/admin/cluster/transfer`<br>`GET /v1/codeq/admin/cluster/node`<br>`POST /v1/codeq/admin/cluster/node/welcome`<br>`POST /v1/codeq/admin/cluster/node/groups/{group}`<br>`POST /v1/codeq/admin/cluster/node/transferred` |

`codeq:admin` opens every route of this table except the ones of
`codeq:operator`. The claim `role` with the value `ADMIN` does the same.

`codeq:topics:manage` is reserved for the topic controller of the platform. A
token that carries it may carry no other scope and no `eventTypes`, and an
external authority confirms each of its requests
([platform topic authority](../platform-topic-authority.md)). To manage topics
with any other token, use `codeq:admin`.

`purge=true` on the deletion of a [subscription](../subscriptions.md#deleting) deletes
the tasks that wait for it, so it asks for both scopes. Only an administrator holds
both. The topic controller gets `403`: it deletes a subscription whose queue is empty,
after a token with `codeq:queues:manage` has purged that queue.

### The operator of an installation

`codeq:operator` opens what reaches across tenants. Nothing includes it, not
even `codeq:admin`, so the administrator of a tenant never sees another tenant.
Give it only to the people and the tools that run the installation. It opens
nothing for a single tenant: a token that also has to look at the queues of its
own tenant needs `codeq:queues:read` too.

It also opens the routes about the [members of the cluster](../cluster-operations.md).
Whoever has it can add a node of their own, which then gets every task of every tenant,
unless [TLS between the nodes](transport.md#raft) keeps it out. The node that carries
out a change calls the others with the token of the request, so all nodes have to accept
the same tokens.

```bash
curl 'http://localhost:8080/v1/codeq/admin/queues?allTenants=true' \
  -H 'Authorization: Bearer <operator-token>'
```

```json
{
  "queues": [
    {"command": "render", "tenantId": "acme", "ready": 12, "delayed": 0, "inProgress": 0, "dlq": 0, "readyByPriority": [{"priority": 0, "count": 12}], "paused": false},
    {"command": "render", "tenantId": "globex", "ready": 0, "delayed": 0, "inProgress": 0, "dlq": 1, "paused": false}
  ]
}
```

It is [the list that a tenant has of its own queues](../../README.md#list-the-queues),
with a `tenantId` in each entry, in the order of the tenants. The entry of tasks
stored without a tenant has none. The server looks at every queue it stores to
answer, so do not poll this often.

The same parameter on `GET /v1/codeq/admin/audit` lists what the administrators
of all tenants did ([audit trail](../audit.md)). Without `codeq:operator` it is
refused with `403`, and with a value other than `true` or `false` with `400`.

## Working on tasks

A worker needs one scope for each operation it uses. The worker stream asks for
the same scopes, by message.

| Scope | Routes | On the stream |
|---|---|---|
| `codeq:claim` | `POST /v1/codeq/tasks/claim`<br>`POST /v1/codeq/tasks/claim/batch` | `Ready` |
| `codeq:heartbeat` | `POST /v1/codeq/tasks/{id}/heartbeat`<br>`POST /v1/codeq/tasks/{id}/progress` | `Heartbeat`, `Progress` |
| `codeq:abandon` | `POST /v1/codeq/tasks/{id}/abandon` | `Abandon` |
| `codeq:nack` | `POST /v1/codeq/tasks/{id}/nack`<br>`POST /v1/codeq/tasks/{id}/defer` | `Nack`, `Defer` |
| `codeq:result` | `POST /v1/codeq/tasks/{id}/result`<br>`POST /v1/codeq/tasks/batch/results` | `Result`, `ResultBatch` |

Besides its scopes, a worker token needs two things:

- A command grant: the claim `eventTypes`, a list of the commands it may claim.
  `*` stands for every command except the reserved ones that start with `cf-`,
  which have to be named. A blank entry grants nothing.
- A subject: the claim `sub`. A lease belongs to a worker inside a tenant, and
  the subject is that worker. Over HTTP the header `X-Worker-Id` can name the
  worker instead, and on the stream `worker_id` in `Hello`.

The name of a worker is a label inside the tenant of its token. It tells workers
apart and does not protect them from each other: one that sends the name of another
worker of its tenant acts for it. Give a worker that must not be able to do so a
[binding-scoped token](#binding-scoped-tokens).

These routes answer `403` with `forbidden` to a valid token without a grant,
without any worker scope or without a subject. A stream whose `Hello` and token
name no worker does not open.

### The commands of a claim

A claim is for the commands it names in `commands`. One without any is for the
commands that the grant lists. `*` lists none, so a worker with that grant alone
names the commands in each claim: a claim for no command gets
`400 invalid_request`, and on the stream a `ReadyRefused` with that code.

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
  other's tasks, unless each of them sends a name of its own in `X-Worker-Id`.

## Binding-scoped tokens

A binding-scoped token ([ADR 0003](../adr/0003-binding-scoped-tokens.md)) gives
one workload one topic. Its scopes are fixed: `codeq:publish` alone to create
tasks, or all worker scopes to work on them. No scope of this page widens it. A
binding-scoped token that carries another scope, and a token with `codeq:publish`
that is not binding-scoped, get `403 binding_scope_denied`.

A binding-scoped token holds the leases of its tasks under its subject, and works on
no others. The server ignores the header `X-Worker-Id` of its requests.

## Upgrading a cluster

The scopes for one group of routes, `codeq:operator` and tokens that create and
work are new in v0.6.0. Upgrade every node before you issue such tokens. An older
node refuses them, a follower may forward a request to a leader that has not
been upgraded, and an older node ignores `allTenants=true` and answers for the
tenant of the token.
