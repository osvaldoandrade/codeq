# ADR 0003: Enforce binding-scoped tokens for workload-cluster QueueTopic bindings

- **Status**: Accepted, and in effect since v0.4.0 (implementation of platform ADR-0022, accepted by the owner on 2026-10-07)
- **Date**: 2026-10-07
- **Deciders**: Osvaldo Andrade
- **Tracks**: Code Foundry CFP-070, customer issue #33; platform ADR-0022 contracts C1.1-C1.5 (revision after architecture review 1)

## Context

Workloads on a workload cluster need to publish to and consume from one tenant
QueueTopic served by the central codeQ. Before this change the producer routes
checked only authentication and tenant, `codeq:admin` or `role: ADMIN` reached
every administrator route, `GET /v1/codeq/tasks/:id[/result]` returned any task
to any authenticated token, `webhook` accepted any URL, and the worker owner
check compared only `task.WorkerID` with the token subject. The only credentials
available to such workloads were installation-wide static tokens.

Tikti will issue short-lived tokens scoped to one tenant and one topic. codeQ
must enforce that scope; it must not trust the request body over the token.

## Decision

A validated token is *binding-scoped* when it carries the `codeq_binding`
object claim. Every token that carries `codeq:publish` must be binding-scoped.
`internal/authclaims.ResolveBindingScope` accepts it only when all of these
hold, else every route answers 403 `{"error":"binding_scope_denied"}`:

- `codeq_binding` has exactly `uid` (1..128 printable characters), `generation`
  (integer >= 1), `policy` (`Publish` or `Subscribe`) and `topicId`;
- `tid` is the only tenant claim and is a valid tenant label;
- `eventTypes` has exactly one entry, a DNS label (never `*`), and
  `topicId == tid + "." + eventTypes[0]`;
- there is no `role`, `tenant_epoch` or `topic_controller` claim;
- `Publish`: `aud` is exactly `codeq-producer` and the scope set is exactly
  `{codeq:publish}`; `Subscribe`: `aud` is exactly `codeq-worker` and the scope
  set is exactly `{codeq:abandon, codeq:claim, codeq:heartbeat, codeq:nack,
  codeq:result}`;
- the subject starts with `codefoundry:workload:`;
- `exp` and `iat` are present and `exp - iat <= 300s`.

The producer, worker and any-token middlewares run the check right after
authentication and before tenant resolution, then apply one route allow-list
keyed on the registered route template and method. The status codes below are
the ones a client receives, given which group authenticates each route (the
producer validator accepts only `aud=codeq-producer`, the worker validator only
`aud=codeq-worker`, and `/admin` authenticates with the producer validator):

| Route | Publish | Subscribe |
|---|---|---|
| `POST /v1/codeq/tasks` | `command == eventTypes[0]`, no `webhook` | 401 (audience) |
| `POST /v1/codeq/tasks/batch` | every item checked before any enqueue; 403 with `index` | 401 |
| `GET /v1/codeq/tasks/:id`, `/:id/result` | tenant and command match, else 404 | same |
| `POST /v1/codeq/tasks/claim`, `/claim/batch` | 401 | commands subset of `eventTypes` |
| `POST /v1/codeq/tasks/:id/{heartbeat,abandon,nack,result}` | 401 | tenant, command and `WorkerID == sub`, else 403 `not-owner` |
| `POST /v1/codeq/tasks/batch/results` | 401 | per item, refused items get `not-owner` |
| `POST /v1/codeq/workers/subscriptions[/:id/heartbeat]` | 401 (worker audience; never promoted) | 403 `route_not_allowed` |
| `GET /v1/codeq/raft/status` | allowed | allowed |
| `/v1/codeq/admin/**` | 403 `route_not_allowed` before `RequireAdmin` | 401 |
| worker and producer gRPC streams | `PermissionDenied route_not_allowed` | same |

`ALLOW_PRODUCER_AS_WORKER` never promotes a binding-scoped or `codeq:publish`
token. A binding-scoped token never takes a role from the dev `X-Role` header.

Independently of token kind, `GET /v1/codeq/tasks/:id` and
`GET /v1/codeq/tasks/:id/result` now return a task only when its `tenantId`
equals the token's resolved tenant (platform follow-up F1, done here). A
foreign task is answered exactly like a missing one (same status and body, no
long-poll): `GET /tasks/:id` gives 404 `{"error":"not found"}` and
`GET /tasks/:id/result` keeps its existing missing-task body, 404
`{"error":"task not found"}`. Platform ADR-0022 C1.2 writes
`{"error":"not found"}` for both; codeQ keeps the existing result body because
changing only the foreign case would create the existence oracle C1.2 forbids,
and changing the missing case would break existing clients.

### Idempotency keys (C1.2: no cross-tenant replay, no oracle with data)

The idempotency index used to be global: `idempo:<key>` with no tenant or
command. A task created by one tenant was returned, with payload and
`tenantId`, to any token of another tenant that sent the same
`idempotencyKey`. Now:

- **Replay is tenant-bound for every token kind.** When a key already maps
  to a task, the Pebble repository and the cluster
  router, which maps the owner's answer back) returns it only when
  `task.tenantId` equals the caller's resolved tenant, by exact match
  (including the empty legacy tenant). Otherwise `POST /v1/codeq/tasks`
  answers 409 `{"error":"idempotency_conflict"}` with no task, no ID and
  nothing enqueued; a `POST /tasks/batch` item gets
  `{"error":"idempotency_conflict"}` and no `task`; a producer-stream
  `CreateAck` gets `ok=false`, `errorMessage="idempotency_conflict"` and no
  `taskId`. Same-tenant replay is unchanged: the original task is returned
  even when the replayed request differs.
- **Binding keys are namespaced.** For a Publish binding token the stored key
  is exactly

  ```
  tid + "\x00" + eventType + "\x00" + idempotencyKey
  ```

  with `tid` and `eventType` taken from the verified token (both restricted
  to `[a-z0-9-]`, so never NUL). Two topics of one tenant never collide, a
  binding key never collides with another tenant's key, and the reviewer's
  probe (a binding token of another tenant reusing a key) creates its own task
  instead of seeing the foreign one. Every other token kind keeps the client
  key unchanged. As defence in depth, a create that returns to a binding token
  a task of another tenant or command is answered with the same 409.
- **NUL is refused in client keys** for every token kind (400
  `{"error":"invalid 'idempotencyKey'"}`; per item in a batch), so no caller
  can write a key inside a binding namespace.
- **Sharded Pebble.** With an idempotency key the new task ID is drawn on the
  key's shard (`shardOf(id) == shardOf(key)`), so the task and its index are
  written by one batch on the shard the replay reads. Previously, with more
  than one shard, the index landed on the task's shard and same-tenant replay
  could miss. One-shard installations are unaffected.
- **Observability.** `codeq_idempotency_conflict_total{route,kind}` (`kind` is
  `binding` or `token`) and one `codeq_idempotency_conflict` warning line with
  route, method, caller tenant, request ID and, for binding tokens, topic and
  binding UID; never the key, task ID, payload or token.

**Migration.** No data migration and no new key format for legacy tokens.
Existing `idempo:` entries keep their raw keys and expire with task retention:
static, admin and other non-binding tokens send the same raw key and still
replay within their own tenant; a cross-tenant hit on an existing entry now
answers 409 instead of the task. Binding keys stored before this change (none
in practice: Tikti does not issue binding tokens yet) would not be found under
the namespace, so a retry spanning the upgrade would create one new task. The
tenant check is effective once the node that executes the create (the Raft
leader after C1.5 forwarding) runs this version.

**Residual.** Legacy keys stay in one global namespace, so a non-binding token
of another tenant learns one bit — that the raw key exists — from the 409, but
never the task, its ID or its tenant. Namespacing legacy keys by tenant needs a
dual-read migration of existing entries and is follow-up work.

The JWKS validator enforces `exp` with zero leeway (`jwt.Parse` without
`WithLeeway`), so an issued token is usable for at most its 300 s lifetime;
the platform keeps 360 s as the conservative revocation bound (C1.4).

### Leader forwarding (platform ADR-0022 C1.5)

codeQ runs three Raft voters behind one ClusterIP Service. A follower used to
answer writes with HTTP 307 to the leader's in-cluster `RAFT_PEER_HTTP_ADDRS`
URL, which a workload cluster cannot resolve, and batch writes on a follower
failed per item or with 500. `internal/leaderforward` now forwards the request
in-process. No client ever receives 307.

- **Target.** Only a value of the configured `RAFT_PEER_HTTP_ADDRS` map or,
  for a node that the map does not name, the address in its member record
  ([ADR 0023](0023-cluster-operations.md)), by exact string, other than this
  node's own URL. Malformed values (not an
  absolute `http`/`https` URL, or with userinfo, query or fragment) are
  excluded at startup. Any other hint, including an unknown leader during an
  election, gives 503 `{"error":"leader_unavailable"}` with `Retry-After: 1`.
- **Request.** Same method, escaped path and query, the buffered body, and
  only `Authorization`, `Content-Type`, the dev-only `X-Role`, `X-Worker-Id`
  and the request ID, plus `X-CodeQ-Forwarded: 1`. The client never uses an
  environment proxy and never follows redirects; a 3xx answer is turned into
  503. Only `Content-Type` and `Retry-After` are copied back. A claim whose
  node loses the leadership while it waits is forwarded with the rest of its
  `waitSeconds`, so its caller never waits longer than it asked.
- **Timeout and ambiguous outcomes.** 10 s, or `waitSeconds` (capped at 30,
  like the scheduler) + 10 s on `POST /tasks/claim` and its batch. The answer
  depends on whether the leader can have received the whole request:
  - not sent (dial or TLS failure, connection refused, or the leader stopped
    reading before the transport accepted every request byte): 503
    `leader_unavailable` with `Retry-After: 1`, like no leader, loop and
    unconfigured target. The leader cannot have applied it.
  - sent, then no answer within the timeout: 504
    `{"error":"leader_forward_timeout"}` **without** `Retry-After`.
  - sent, then the connection failed (leader lost mid-request, reset): 502
    `{"error":"leader_forward_interrupted"}` **without** `Retry-After`.

  "Sent" means Go's `httptrace` `WroteRequest` fired without error: every
  request byte was accepted by the transport. At most its final 4 KiB write
  buffer may still be unflushed; that case is treated as sent (fail closed).
  The transport never re-sends a non-idempotent forwarded request after
  bytes were written. A 504 or 502 create may have been applied: a client
  retries it only with the same `idempotencyKey` (replayed, tenant-bound)
  or after reading the task state. Previously every failure was 503 with
  `Retry-After: 1`, which invited a retry that could duplicate an applied
  create.
- **Loop prevention.** A request that already carries `X-CodeQ-Forwarded`
  is never forwarded again and gets 503 `leader_unavailable` with
  `Retry-After: 1`. The header carries no authority: the leader re-runs
  authentication, the binding allow-list and every controller rule.
- **Order.** The gate runs after authentication, the binding allow-list and
  worker scope checks (a follower never forwards an unauthenticated or
  route-refused request) and before rate limiting and the controller (the
  leader counts the request once).
- **Body.** Bodies up to 16 MiB are buffered for replay. A larger body that
  must be forwarded gets 413 `{"error":"request_too_large"}`; the leader
  applies no new limit. codeQ had no task-route body limit before, so this
  is the limit the platform ADR's "existing limits" resolves to.
- **Observability.** `codeq_leader_forward_total{route,result}` with `route`
  a registered template and `result` one of `ok`, `upstream_unavailable`,
  `loop`, `unconfigured`, `no_leader`, `body_too_large`, `timeout`,
  `canceled`, `error`, `interrupted`, `redirect_refused`, `disabled`
  (`timeout` and `canceled` count both the pre-send 503 and the post-send
  answer; the log line's `status` tells them apart). One
  `codeq_leader_forward` log line per failed decision (debug on success) with
  route, method, result, status, leader URL, request ID and duration; never
  `Authorization`, the body or a token.

Amendment (2026-12-28) to the target and the 503, from the work on the shutdown of a node
([ADR 0023](0023-cluster-operations.md), #786). A shard has no leader for some
milliseconds while one node hands it to another, and for a second or two after its
leader was lost. A write that came then got the 503 at once, and a client that repeated
it at once got it again.

- *A write waits for the next leader*, for two seconds in all from its arrival. The node
  looks at what Raft tells it, reads the body only after that, and then forwards the
  request or serves it. It does the same when the leader could not be reached or has
  refused the request before it wrote anything. After the two seconds the answer is the
  503 from above. A 504 or 502 is never followed by another try.
- *Only the node that got the request from the client waits.* One that carries
  `X-CodeQ-Forwarded` is refused at once, so the time counts once. Claims do not wait,
  and neither do reads and the routes that change the members of the cluster.
- *An answer that nobody confirms any more is dropped*, and the request goes to the next
  leader in the same way. That is an answer without a commit
  ([ADR 0028](0028-one-change-of-a-task-at-a-time.md#answers-without-a-commit)) whose node
  has lost the lead while it asked the others. A node that gets no majority and knows of
  no other leader refuses the request at once. It has asked for up to two seconds then.
- *A node that became the leader meanwhile serves the request itself.* The handler that
  ran before has answered nothing and cannot run twice, so the request goes through the
  HTTP API of the node once more, as a forwarded one does.
- *A claim that a stopping node has passed on ends with an empty answer.* It can wait on
  the leader for longer than the node has. The metric counts it as `canceled`.

**Which Raft group decides.** There is one Raft group per Pebble shard.
`RAFT_MUX_ENABLED` only shares the Raft transport port; it does not change
the group set. Both installations run one shard with mux enabled, so every
route is governed by that single group. With `numShards > 1`:

| Route | Group touched | Gate before the controller | After the controller |
|---|---|---|---|
| `POST /tasks` | `hash(new task ID)`, unknown in advance | forward when one peer leads every group, else local | the exact group's not-leader hint is forwarded |
| `/tasks/:id/{heartbeat,abandon,nack,result}` | `hash(task ID)` | same | same |
| `PUT`/`DELETE /admin/topics/:name` | group 0 | same | same |
| `/tasks/claim`, `/tasks/claim/batch` | every group this node leads (fan-out) | local when this node leads at least one group; forward when one peer leads every group; else 503 | `/claim/batch` forwards only when nothing was claimed |
| `/tasks/batch`, `/tasks/batch/results` | per item, `hash(ID)` | same as claims, before any item | per-item results (legacy) |

So a batch on a node that leads no group is forwarded whole when one peer
leads every group and is refused with 503 (retryable, nothing processed) when
leadership is split; a node that leads at least one group keeps the legacy
per-item results, where items for groups it does not lead report `not leader`.
A forwarded single create can still meet a group led by a third node and then
gets 503, because the leader never forwards again. Single-shard installations
are not affected by these split-leadership cases.

Refusals increment `codeq_binding_scope_denied_total{reason,route}` (bounded
labels) and write one `codeq_binding_scope_denied` log line with code, reason,
route, request ID and, when known, tenant, topic, policy and binding UID. Tokens
and the `Authorization` header are never logged.

## Consequences

- Nothing issues binding-scoped tokens until Tikti enables its exchange, so the
  enforcement is unconditional and needs no flag.
- Static tokens, `codeq:admin`, `role: ADMIN` and the topic-controller scope
  behave as before on every route except the task reads.
- Behavior change: a token can no longer read a task of another tenant. The
  installation static producer and worker resolve to the platform tenant (for
  example `local-tenant`) and can read only that tenant's tasks; tasks they
  create, and tasks claimed with them, are in that tenant, so their own flows
  are unaffected. `codeq:admin` gains no cross-tenant read; aggregate
  administration stays on `/admin`.
- Rolling back codeQ while Tikti issues binding tokens would let an older codeQ
  treat `codeq:publish` as an unrestricted producer token: disable Tikti first
  and wait 360 s.
- Webhooks and subscriptions remain unrestricted for legacy tokens; general
  URL egress validation is follow-up work.
- Behavior change (idempotency): reusing another tenant's `idempotencyKey`
  answers 409 `idempotency_conflict` instead of returning that tenant's task,
  and a key containing NUL is refused with 400. Clients that shared keys
  across tenants must use distinct keys.
- Rolling back codeQ re-opens the global idempotency replay and drops the
  binding namespace (binding retries across the rollback create new tasks):
  disable Tikti binding issuance first, as above.
- Behavior change (C1.5): followers no longer answer 307. Clients that relied
  on following the redirect now get the leader's answer directly, or 503
  `leader_unavailable` with `Retry-After: 1`. Unknown-leader writes that
  answered 400 or 500 now answer that 503. A forward that failed after the
  request was sent answers 504 `leader_forward_timeout` or 502
  `leader_forward_interrupted` without `Retry-After`; SDKs must not retry
  those blindly.
- Residual (C1.5): the bearer token crosses one more in-cluster HTTP hop,
  follower to leader, in the same trust zone and over the same transport as
  the existing edge to `codeq:8080` hop. It goes only to configured peers.

## Alternatives considered

- A feature flag in codeQ: rejected; the issuer flag already gates exposure and
  a codeQ flag would add a fail-open configuration.
- Enforcing scope in each controller only: rejected; the allow-list must refuse
  admin routes before `RequireAdmin` and must cover routes added later.

## References

- Code Foundry platform ADR-0022, contract C1.
- [ADR 0002](0002-tenant-claim-resolution.md), [platform topic authority](../platform-topic-authority.md).

## Since then

The code has what this record decides since v0.4.0. Later releases changed these parts:

- **Refusals** (v0.6.0, [ADR 0017](0017-v1-contract.md)). The body is
  `{"error": "<code>", "message": "<text>"}`, and the codes have other names: `not-owner`
  is `not_lease_owner`, `not found` and `task not found` are both `task_not_found`,
  `request_too_large` is `payload_too_large`, and an item of a batch that this node does
  not lead answers `leader_unavailable`. On the streams of v1 (v0.9.0) an ack has the code
  in `refusal.code`.
- **The allow-list** also has `POST /v1/codeq/tasks/:id/cancel` for a publish token,
  `/progress` and `/defer` for a subscribe token, and `GET /v1/codeq/whoami` for both. The
  routes of worker subscriptions are gone since v0.9.0.
- **Administrator routes** (v0.6.0, [ADR 0018](0018-tenant-isolation-and-scopes.md)).
  `RequireAdmin` gave way to a scope for each group of routes, so the other tokens no
  longer behave as before. A binding token is refused before any of them, as decided.
- **`ALLOW_PRODUCER_AS_WORKER`** was removed in v0.7.0. A producer token works on tasks
  by its scopes and `eventTypes`, and a binding token never does. The `X-Role` header
  counts only with `devAllowRoleHeader` (v0.5.16).
- **Idempotency keys.** Since v0.5.16 the key of every other token is stored with its
  tenant, which is the follow-up that "Residual" names. v1.0.0 no longer finds a key that
  v0.5.15 or an older release has stored.
- **Forwarding.** Every node refuses a body over `limits.maxBodyBytes`, 1 MiB by default,
  before it forwards (v0.6.0). A forwarded request also carries the trace context
  (v0.7.0), and the answer brings `WWW-Authenticate` back (v0.8.0).
- **The static ring** and its cluster router went away with v0.6.0, so the words about
  the router in the part on idempotency describe nothing.
- **Webhooks.** `webhooks.denyPrivateNetworks` refuses a `webhook` that leads into a
  private network. It came with v0.5.16 and is on by default since v0.6.0, which is the
  other follow-up.
