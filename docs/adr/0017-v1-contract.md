# ADR 0017: The v1 contract: errors, limits, task metadata, OpenAPI, versioned protos, removed surface

- **Status**: Superseded by [0029](0029-a-release-stands-alone.md)
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: [roadmap to 1.0](../roadmap-1.0.md) items N1, D7, D8, D12, Q8, C1–C3 and R1; issues #736, #664, #687

Code references are to `main` at `095589c`.

## Context

Version 1.0 is a promise that what clients depend on stops changing. Today
several parts of that surface are not in a state worth freezing.

- **Errors are strings.** The repository returns `errors.New("not-found")`
  and handlers compare the text
  (`internal/server/http/tasks/heartbeat_controller.go:41-44`), which ADR
  0001 forbids. An unknown task on heartbeat or abandon answers `500`
  (#736). The `error` field of a response is sometimes a code
  (`idempotency_conflict`, `task_not_in_dlq`) and sometimes a message. The
  stream acks carry `error_message` only.
- **Limits are undeclared.** Create and result bodies have no limit on the
  leader; a follower that must forward refuses above 16 MiB
  (`internal/leaderforward/forwarder.go:65`), so the same request succeeds
  or fails by the node it reaches. Delay and lease have no ceiling. A
  command only has to be non-blank
  (`internal/services/scheduler_service.go:98-102`), while queue keys are
  split on `/` when the dispatch index is rebuilt
  (`internal/storage/adapter/pebble/task_recovery.go:36-38`): a command
  containing `/` is accepted and its ready tasks are stranded by a restart.
- **A task carries no caller metadata.** `traceParent` and `traceState`
  exist on the model (`pkg/domain/task.go:55-58`), but neither create path
  fills them and `workerpb.Task` has no field for them.
- **Nothing describes the API to a machine.** There is no OpenAPI document.
  The protos live in the unversioned packages `workerpb` and `producerpb`,
  and CI only checks that the stubs are current.
- **Surface from earlier designs is still exposed**: the static-ring
  cluster mode (`internal/cluster`, `cluster.*`), the `sharding.*` and
  `redis*` configuration keys, which are validated and then unused, the
  `--redis-addr` flag, the `migrate-shards` command that only returns an
  error, and the deprecated `pkg/app` and `pkg/persistence`.
- There is no `CHANGELOG.md`, no `UPGRADING.md` and no written
  compatibility statement.

## Decision

**What 1.0 promises.** From 1.0.0, semantic versioning covers:

- the HTTP API under `/v1/codeq`: routes, fields, status codes and error
  codes;
- the gRPC packages `codeq.worker.v1` and `codeq.producer.v1`;
- the Go packages `pkg/producerclient`, `pkg/workerclient`,
  `pkg/adminclient`, `pkg/domain`, `pkg/auth` and `pkg/api`;
- configuration keys and environment variables;
- metric names and labels;
- the on-disk format and the upgrade path (ADR 0024).

A minor release only adds. It may also raise a limit, such as the length of a
name, and clients do not check answers against one. Removal needs a major
release and a deprecation of at least one minor.

**Before 1.0, an incompatible change is announced one release ahead** in
`CHANGELOG.md` and `UPGRADING.md`. Where it costs little, the announcing
release also logs a warning when the affected option or route is used.

**Errors.** Every non-2xx HTTP response is
`{"error": "<code>", "message": "<text>"}`. `error` stays a string, so a
client that only prints it keeps working; it is now always a stable
`snake_case` code. Each code has one status. The initial table:

| Code | Status |
|---|---|
| `invalid_request` | 400 |
| `unauthorized` | 401 |
| `forbidden`, `not_lease_owner` | 403 |
| `task_not_found`, `not_found` | 404 |
| `task_not_in_progress`, `task_in_progress`, `task_not_in_dlq`, `task_already_finished`, `idempotency_conflict`, `task_id_conflict` | 409 |
| `payload_too_large` | 413 |
| `rate_limited`, `queue_full`, `storage_capacity` | 429 |
| `leader_unavailable` | 503 |

Inside the server, errors are typed values in `internal/core` (ADR 0001,
#664, #687) and are mapped to a response in one place
(`internal/server/http/tasks/respond.go`). Stream acks and `ServerError`
carry the same code in a `code` field.

**Limits.** Each limit is a configuration key with a default, and exceeding
one answers with its own code.

| Limit | Default | Today |
|---|---|---|
| Request body of create and result | 1 MiB | none |
| Items per batch, on HTTP and on the streams | create 100, results 100, claim 10 | HTTP only |
| `delaySeconds` and `runAt` ahead of now | 30 days | none |
| `leaseSeconds` of a claim or heartbeat | 12 hours | none |
| Command name | 1–200 characters of `[A-Za-z0-9._:@+-]`, starting with a letter or digit | non-blank |

The command rule is the task ID rule (ADR 0008). Tasks stored under a
command outside the rule stay readable and claimable; only creating new
ones is refused.

**Task model additions.** Fields that must exist before the freeze:

- `metadata`: a map of string to string, at most 16 entries, keys up to 64
  characters and values up to 256. It is stored with the task, returned to
  workers and readers, and usable as an exact-match filter in admin
  listings.
- `traceParent` and `traceState` are filled at create from the request's
  trace context, or from explicit fields, and reach the worker on both
  transports.

Fields added by other ADRs (`deferrals`, cancellation, concurrency key) land
before the freeze too.

**OpenAPI.** `api/openapi/codeq.v1.yaml` (OpenAPI 3.1) is the source of
truth for HTTP. A test walks the registered routes (`gin.Engine.Routes()`)
and fails when a route is missing from the document or the document names
a route that is not registered. The document is published with each
release. CI compares it with the document of the last release tag, and a
change that breaks clients fails unless the changelog announces it.

**Protos.** The packages become `codeq.worker.v1` and `codeq.producer.v1`.
For one release the server registers the old and the new service names;
the next release removes the old ones. `buf breaking` against the last
release tag runs in CI. Both listeners serve the gRPC health and
reflection services. The v1 messages add what HTTP already has or other
ADRs introduce: progress, defer, the cancellation notice, trace context
on `Task`, `code` on acks, and a `NOT_LEADER` error that names the leader.

**Go SDK.** The 1.0 surface is `producerclient`, `workerclient` and a new
`adminclient`. The worker client renews leases, reconnects and drains on
shutdown; both clients accept an HTTP transport, so they work against an
install whose streams are off (the default,
`pkg/config/config.go:74-86`).

**Removed before 1.0**, each announced one release ahead:

| Surface | Removed in |
|---|---|
| Static-ring cluster mode: `internal/cluster`, `cluster.*` | v0.6.0 |
| `sharding.*`, `redisAddr`, `redisPassword`, `--redis-addr`, `codeq migrate-shards` | v0.6.0 |
| `pkg/app`, `pkg/persistence` (deprecated by ADR 0001) | v0.6.0 |
| `allowProducerAsWorker`, and the commands that a claim without commands was for | v0.7.0 |
| The `Deployment` of the Helm chart, with `autoscaling` | v0.8.0 |
| Queue-ready worker subscriptions (ADR 0025) | v0.9.0 |
| The gauge `codeq_queue_depth` | v0.9.0 |
| Inline artifacts stored as `file://` paths (`internal/providers/uploader.go`) | v1.0.0 |
| `localArtifactsDir`, and `config.localArtifactsDir` of the Helm chart | v1.0.0 |
| The stream names `workerpb.WorkerStream` and `producerpb.ProducerStream`, with `pkg/api/workerpb` and `pkg/api/producerpb` | v1.0.0 |
| `taskId`, `eventType`, `status` and `completedAt` at the top of a callback (ADR 0026) | v1.0.0 |
| `Connect`, `Session` and `ErrDraining` of `pkg/producerclient`; `Abandon`, `ErrDraining`, `Config.IdleBackoff` and `Task.LeaseUntil` of `pkg/workerclient` | v1.0.0 |
| `raft.topicCatalogProtocol`, `raft.scheduleCatalogProtocol` (ADR 0024) | v1.0.0 |
| The built-in identity service, `config.DefaultIdentityServiceURL` | v1.0.0 |
| `allowedClockSkewSeconds`, `identityServiceApiKey`, `jwks.Config.ClockSkew` | v1.0.0 |
| Idempotency keys as v0.5.15 and older releases stored them | v1.0.0 |
| The context helpers of `pkg/domain` for a create, `CmdGenerateMaster`, `CmdGenerateCreative` | v1.0.0 |

[UPGRADING.md](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/UPGRADING.md) says for each release what to do about them, and
[Compatibility](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/compatibility.md) what stays from v1.0.0 on.

## Consequences

- Clients that match error text switch to codes. The `error` field keeps
  its type.
- The body limit can refuse a payload that was accepted before. The
  announcing release logs each request that would be refused.
- Deployments on the static-ring mode move to Raft or to a single node.
  There is no in-place conversion; the path is a new cluster and a drain
  of the old one.
- Removing the cluster mode ends its remaining idempotency race (#734) and
  means later features are built once, not once per mode.
- `pkg/app` is today the only public way to build a server with a custom
  auth provider compiled in. Its removal comes with a small public entry
  point that takes the same options, so auth stays pluggable without a
  fork.
- The repository gains `api/openapi`, and a route cannot be added without
  describing it.
- gRPC clients regenerate stubs once, with one release in which both
  package names work.

## Alternatives considered

- **`error` as an object (`{"error": {"code", "message"}}`)**: tidier, and
  it breaks every client that reads `error` as a string today.
- **Generate OpenAPI from handler annotations**: the document would follow
  the code. Writing it first and testing the routes against it makes the
  contract the thing reviewed.
- **Keep the proto package names**: nothing to migrate, and nowhere to
  put a v2.
- **Keep the static-ring mode "for reference"**: every feature after this
  ADR would need a second implementation in `internal/cluster`, or would
  silently not exist there.

## Open questions, settled

Settled on 2026-12-25, when the roadmap was started. They hold unless a later
ADR changes them.

1. Are 1 MiB, 30 days and 12 hours the right defaults?

   *Answer*: Yes: 1 MiB, 30 days and 12 hours. Each is a configuration key,
   so an installation that needs more sets more.

2. Inline artifacts: remove them, or replace the local-disk uploader with
   an object-store one? Today they are written to the disk of one node and
   there is no route to read them back.

   *Answer*: Inline artifacts are removed in v1.0.0. A result carries JSON;
   a large output belongs in the caller's own storage, with a reference in
   the result.

3. Should the announcing release refuse to start on a removed
   configuration key, or only warn?

   *Answer*: The announcing release warns. The release that removes a key
   refuses to start with it and points to `UPGRADING.md`.

## References

- ADR 0001 (typed errors, `pkg/` as a stable surface).
- ADR 0008 (task ID rule reused for commands).
- ADR 0024 (on-disk format and upgrade path).
- Issues #736, #734, #664, #687.
