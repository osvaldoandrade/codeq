# ADR 0018: Tenant isolation and least-privilege scopes

- **Status**: Accepted; rule 6 amended by [0030](0030-the-scopes-of-a-worker-token-decide.md)
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: [roadmap to 1.0](../roadmap-1.0.md) items N2 and D9
- **Revised**: 2026-12-28: workers can name themselves over HTTP (question 2,
  [#906](https://github.com/osvaldoandrade/codeq/issues/906)).

## Context

codeQ is multitenant. The tenant of a request comes from the validated
token (ADR 0002), and binding-scoped tokens narrow a workload to one topic
(ADR 0003). Beyond that, authorization has three coarse levels: a producer
token, a worker token with the `codeq:*` worker scopes, and an
administrator (`codeq:admin` or the `ADMIN` role). The one narrow grant is
`codeq:topics:manage`.

Two consumers have shown that this is too coarse:

- A service that only manages schedules must hold `codeq:admin`, which
  opens every administrative route of its tenant.
- A tenant API key cannot act as a worker. The only way to let it consume
  is the server-wide switch `allowProducerAsWorker`, which lets every
  producer token of the installation consume.

The isolation rules themselves were never written down in one place: each
route applies them in its own handler. An audit in December 2026 compared
the routes against the rules below and found paths that do not meet them.
Those findings are tracked privately until they are fixed; this ADR records
the rules and how they are kept.

## Decision

**1. The tenant is part of every authorization decision.** A request reads
or changes only objects of the tenant in its token. An object of another
tenant answers exactly as a missing object does, so no route tells a caller
that a foreign object exists.

**2. Owning a lease means tenant plus worker.** An operation by a lease
holder (heartbeat, progress, nack, defer, abandon, result) is allowed when
the task belongs to the caller's tenant and was leased to the caller's
worker identity. A worker identity supplied by the client is a label
inside its tenant, never an identity on its own.

**3. Keys chosen by a client are scoped by tenant.** Two tenants can use
the same idempotency key, deduplication key, schedule name, topic name or
subscription name without affecting each other. The idempotency index,
which is shared today by design and answers `409` to another tenant
(`internal/server/http/tasks/idempotency.go:37-48`), moves to keys
prefixed with the tenant; for one release a lookup that misses reads the
old key and accepts it only for a task of the caller's tenant.

**4. Views across tenants need the operator scope.** `codeq:operator` is a
new scope that no tenant token carries. It is required by every route that
reports or changes more than one tenant, and by cluster administration
(ADR 0023). `codeq:admin` never implies it.

**5. Narrower administrative scopes.** `codeq:admin` keeps granting all of
them for its tenant.

| Scope | Grants |
|---|---|
| `codeq:topics:manage` | Topic routes (exists) |
| `codeq:schedules:manage` | Schedule routes |
| `codeq:queues:read` | Queue statistics and task listings |
| `codeq:queues:manage` | Pause, resume and purge (ADR 0020) |
| `codeq:dlq:manage` | Requeue and delete |
| `codeq:tasks:cancel` | Cancel (ADR 0019) |
| `codeq:operator` | Views across tenants, cluster routes, audit trail |

**6. One token may produce and consume.** A token is accepted on worker
routes when it carries the worker scopes and a command grant, whatever its
audience. `allowProducerAsWorker` is deprecated and removed one release
later.

**7. Nothing that widens access depends on a default.** A development
shortcut is enabled by an explicit setting, and the server logs a warning
at startup while one is on.

**8. A conformance suite keeps the rules.** An end-to-end test lists every
registered HTTP route and every stream message, and calls each with a valid
token of a second tenant against objects of the first. The expected answer
is the one for a missing object, or `403`. A route that is not in the
suite's table fails the test, so a new route cannot be merged without its
isolation case. The suite runs with the integration tests, next to
`binding_scope_e2e_test.go` and `idempotency_scope_e2e_test.go`.

## Consequences

- Isolation becomes a property the build checks, not one each handler has
  to remember.
- Issuers can mint tokens that do one job. Existing `codeq:admin` tokens
  keep working.
- Tools that look across tenants, including the operator views of the web
  console (ADR 0027), need a token with `codeq:operator`.
- The idempotency index changes its key format and needs one release of
  dual reads.
- Deployments that rely on a development shortcut must turn it on
  explicitly after the upgrade; the change is announced one release ahead
  (ADR 0017).

## Alternatives considered

- **Roles only (`ADMIN`, `USER`)**: this is the coarse model that made a
  schedule manager a full administrator.
- **An access-control list per route in the server configuration**: a
  second place to describe permissions, and one that needs a restart to
  change.
- **Leave isolation to code review**: the audit shows review did not keep
  it.

## Open questions, settled

Settled on 2026-12-25, when the roadmap was started. They hold unless a later
ADR changes them.

1. Client-chosen task IDs (ADR 0008) are one namespace for all tenants: a
   second tenant creating an existing ID gets `409`. Scoping them by tenant
   changes the primary key of a task and every route that takes an ID.
   Should that happen before the on-disk format freezes, or is the
   documented `409` an accepted exception to rule 3?

   *Answer*: Task IDs stay one namespace for all tenants, and the `409` for
   an ID that exists elsewhere is the documented exception to rule 3. The ID
   is the primary key of a task and part of every route; scoping it would
   change both for a case a tenant avoids by choosing IDs that are not
   guessable.

2. On HTTP the worker identity is the token subject, so two processes that
   share a token are one worker and can settle each other's tasks. Should
   HTTP workers be able to send an instance label, as stream workers do?

   *Answer*: Not in 1.0. An instance label for HTTP workers can be added
   later without breaking anyone, because its absence means what it means
   today.

   *Revised answer*: Yes, with the header `X-Worker-Id`. Without a label, a
   process that has lost its lease to another one with the same token does not
   hear of it, and can take the task away from the other one. It is a label as
   `worker_id` is on the stream, and a binding-scoped token cannot choose it.

3. Rule 6 needs the identity provider to issue worker scopes and command
   grants on API keys. Which claims will it use?

   *Answer*: The claims worker tokens carry already: the `codeq:*` worker
   scopes and the command grant (`eventTypes`). A token that has both may
   work, whoever issued it.

## References

- ADR 0002 (one canonical tenant claim).
- ADR 0003 (binding-scoped tokens).
- `docs/security/tenant-claim-threat-model.md`.
- `docs/platform-topic-authority.md` (the `codeq:topics:manage` scope).
