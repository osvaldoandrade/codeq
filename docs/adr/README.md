# Architecture Decision Records

This directory holds Architecture Decision Records (ADRs) for codeq.

An ADR captures a single architecturally significant decision: the
context, the choice that was made, the trade-offs accepted, and the
alternatives that were rejected. ADRs are immutable once accepted; a
later decision that supersedes them is recorded as a new ADR with the
older one marked `Superseded`.

## When to write an ADR

Write one when the change:

- alters the dependency direction between layers (domain / application /
  storage / transport);
- changes the public surface of `pkg/` (adds, renames, deletes);
- introduces or replaces a runtime dependency (database engine, queue,
  consensus library, auth provider);
- redefines a wire-level contract (HTTP route shape, gRPC service, event
  schema);
- changes a security boundary (authn, authz, tenant isolation);
- accepts a trade-off that future maintainers would otherwise reverse
  (e.g., choosing eventual over strong consistency, or in-memory state
  over persistence).

A one-line fix, a bug patch, or a pure refactor that preserves behavior
does not need an ADR.

## File naming

`NNNN-kebab-case-title.md` where `NNNN` is the next zero-padded sequence
number. Sequence is per-repo, not per-area.

## Template

Copy `template.md` to start a new ADR.

## Status lifecycle

```
Proposed → Accepted → (Superseded by NNNN | Deprecated)
```

- **Proposed**: open for discussion in a PR.
- **Accepted**: merged to `main`; the decision is in effect.
- **Superseded by NNNN**: a later ADR replaces this one. Keep the file;
  add the supersession line at the top.
- **Deprecated**: the decision no longer applies but no replacement was
  written. Rare.

## Index

| # | Title | Status |
|---|---|---|
| [0001](0001-target-architecture.md) | Target architecture (layered + hexagonal) | Accepted |
| [0002](0002-tenant-claim-resolution.md) | Resolve one canonical tenant claim | Accepted |
| [0003](0003-binding-scoped-tokens.md) | Enforce binding-scoped tokens for workload-cluster QueueTopic bindings | Accepted |
| [0004](0004-deduplicate-waiting-tasks.md) | Deduplicate creates while a task waits | Accepted |
| [0005](0005-list-tasks-by-queue-state.md) | List the tasks of a queue state | Accepted |
| [0006](0006-recurring-schedules.md) | Recurring schedules | Accepted |
| [0007](0007-task-progress.md) | Task progress reported by the lease holder | Accepted |
| [0008](0008-client-chosen-task-ids.md) | Client-chosen task IDs | Accepted |
| [0009](0009-dlq-operations.md) | Requeue and delete dead-lettered tasks | Accepted |
| [0010](0010-absolute-task-expiry.md) | Opt-in absolute task expiration | Accepted |
| [0011](0011-per-voter-raft-advertise-address.md) | Every Raft voter advertises its own peer address | Accepted |
| [0012](0012-acknowledged-absolute-tasks-leave-nothing.md) | An acknowledged absolute task leaves nothing behind | Accepted |
| [0013](0013-retire-expired-absolute-rows-in-batches.md) | Retire expired absolute rows in batches | Accepted |
| [0014](0014-jwks-key-set-cache.md) | Cache the JWKS key set, bound its staleness and answer 503 when it is unusable | Accepted |
| [0015](0015-dispatch-memory-proportional-to-hints.md) | Leader dispatch memory proportional to queued hints | Accepted |
| [0016](0016-delivery-accounting.md) | Delivery accounting: attempts count deliveries, defer, dead-lettered failures | Accepted |
| [0017](0017-v1-contract.md) | The v1 contract: errors, limits, task metadata, OpenAPI, versioned protos, removed surface | Superseded by [0029](0029-a-release-stands-alone.md) |
| [0018](0018-tenant-isolation-and-scopes.md) | Tenant isolation and least-privilege scopes | Accepted; rule 6 amended by [0030](0030-the-scopes-of-a-worker-token-decide.md) |
| [0019](0019-task-cancellation.md) | Task cancellation | Accepted |
| [0020](0020-enforced-queue-policy.md) | Queue policy is enforced: retry, retention, dead-letter routing, pause and purge | Accepted |
| [0021](0021-concurrency-limits-and-keys.md) | Concurrency limits, concurrency and ordering keys, throttling and quotas | Accepted |
| [0022](0022-transport-security.md) | Transport security on every listener | Accepted |
| [0023](0023-cluster-operations.md) | Cluster operations: membership, leadership transfer, drain, backup and durable defaults | Accepted |
| [0024](0024-upgrade-contract.md) | Upgrade contract: data format marker, cluster version gate, mixed-version tests | Superseded by [0029](0029-a-release-stands-alone.md) |
| [0025](0025-fan-out-topics.md) | Fan-out topics with subscriptions; retiring queue-ready subscriptions | Accepted |
| [0026](0026-durable-callbacks-and-events.md) | Durable callbacks and task lifecycle events | Accepted |
| [0027](0027-embedded-web-console.md) | Embedded web console | Accepted |
| [0028](0028-one-change-of-a-task-at-a-time.md) | One change of a task at a time | Accepted |
| [0029](0029-a-release-stands-alone.md) | A release stands alone | Accepted |
| [0030](0030-the-scopes-of-a-worker-token-decide.md) | The scopes of a worker token decide | Accepted |
| [0031](0031-a-topic-for-any-queue.md) | A topic may have the name of any queue | Accepted |
| [0032](0032-codeq-is-written-in-rust.md) | codeQ is written in Rust | Accepted |
| [0033](0033-eben-stores-the-data.md) | eben stores the data | Accepted |
| [0034](0034-a-raft-of-our-own.md) | A Raft of our own, after hashicorp/raft | Accepted |
| [0035](0035-crates-and-layers.md) | Crates, layers and dependencies | Accepted |
