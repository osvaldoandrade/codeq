# Roadmap to 1.0

This is the plan that takes codeQ from v0.5.15 to 1.0.0: which features are
added, in which order, and what has to be true before the version is
called 1.0.

Version 1.0 is the point where codeQ does what its documents say, and CI
shows it: the HTTP API under `/v1`, the gRPC protocols, what delivery means,
the configuration and the Go SDK are written down and held to the code. That
decided the order: whatever corrected one of them came first, and the larger
features were built on the corrected form.

Nothing is frozen with 1.0. A release stands alone
([ADR 0029](adr/0029-a-release-stands-alone.md)): it reads the data of its
own format, and its changelog says what it changed.

Each feature below is one issue. A feature that changes a contract has an
ADR, in status `Proposed` until it is accepted; the ADR, not this page, is
where the design is argued.

- **Size** is relative effort: S, M or L.
- **State** is the release that shipped the feature, or open.
- **Breaking**: the feature changes behavior that clients or operators
  depend on.
- Findings and code references were taken from `main` at `095589c`
  (v0.5.15).

## What 1.0 means

1.0.0 is released when all of these hold:

1. The contract is written: an OpenAPI document for `/v1` and versioned
   protos, and CI holds both to the code.
2. Every policy field the API accepts is enforced or refused.
3. A conformance suite proves that no route reads or changes the data of
   another tenant.
4. A three-node cluster can be installed with the Helm chart, have a node
   replaced and be restored from a backup, by following the documentation,
   and CI does each of these.
5. TLS is available on every listener.
6. Sous, the main consumer of codeQ, runs on the release candidate with
   the official Go SDK and without the workarounds it carries today.
7. The fault-injection suite passes: no acknowledged task is lost.

What shows each of them, and what is still missing, is in
[the checklist for 1.0.0](release-1.0-checklist.md).

## v0.5.16: notice and isolation

Released: [v0.5.16](https://github.com/osvaldoandrade/codeq/releases/tag/v0.5.16).

A small release that goes out before any incompatible change.

| ID | Feature | Why | Size | ADR | Issue | State |
|---|---|---|---|---|---|---|
| N1 | Announce incompatible changes: a changelog, notes for an upgrade, startup warnings | Without them the one-release notice cannot be given | S | [0017](adr/0017-v1-contract.md) | #759 | v0.5.16 |
| N2 | Tenant isolation: audit fixes and a conformance suite | The rules were never checked route by route | M | [0018](adr/0018-tenant-isolation-and-scopes.md) | #760 | v0.5.16 |

## v0.6.0: the delivery contract

Released: [v0.6.0](https://github.com/osvaldoandrade/codeq/releases/tag/v0.6.0).

Tracking issue: #804.

What a delivery, a retry and an error mean. These change behavior, so they
land first.

| ID | Feature | Why | Size | ADR | Issue | State |
|---|---|---|---|---|---|---|
| D1 | `attempts` counts deliveries (breaking) | `maxAttempts: 5` gives 3 runs today | M | [0016](adr/0016-delivery-accounting.md) | #740 | v0.6.0 |
| D2 | `defer`: give a task back with a delay, without counting | A worker with no room can only nack, which costs attempts | M | [0016](adr/0016-delivery-accounting.md) | #761 | v0.6.0 |
| D3 | Every failed task is dead-lettered and can be requeued | A task failed by its result cannot be listed or requeued | M | [0016](adr/0016-delivery-accounting.md) | #762 | v0.6.0 |
| D4 | Server backoff on nack, and jitter that is random | Backoff applies only to expired leases and repeats the same delays | S | [0016](adr/0016-delivery-accounting.md) | #763 | v0.6.0 |
| D5 | A waiting claim wakes when a task arrives | Long-poll and streams poll on a timer | M | — | #764 | v0.6.0 |
| D6 | A claim nobody receives is released | A caller that gave up leaves the task leased until expiry | S | [0016](adr/0016-delivery-accounting.md) | #765 | v0.6.0 |
| D7 | Stable error contract (breaking) | Errors are matched as text; unknown tasks answer `500` | M | [0017](adr/0017-v1-contract.md) | #766 | v0.6.0 |
| D8 | Declared limits (breaking default) | No limit on body, delay or lease; some command names break recovery | S | [0017](adr/0017-v1-contract.md) | #767 | v0.6.0 |
| D9 | Least-privilege scopes | Managing schedules needs full admin; an API key cannot be a worker | M | [0018](adr/0018-tenant-isolation-and-scopes.md) | #768 | v0.6.0 |
| D10 | Health and version endpoints | The Helm chart probes a route the server does not serve | S | — | #769 | v0.5.16 |
| D11 | Configuration that loads and validates | The example YAML does not load; unknown keys pass silently | S | — | #770 | v0.6.0 |
| D12 | Remove the static-ring cluster mode and Redis-era leftovers (breaking) | Every later feature would need a second implementation | M | [0017](adr/0017-v1-contract.md) | #771 | v0.6.0 |

Also in this release: #736 (with D7), #744 and #734 (closed by D12).

## v0.7.0: queue control

Released: [v0.7.0](https://github.com/osvaldoandrade/codeq/releases/tag/v0.7.0).

Tracking issue: #805.

What an operator and a producer can do to a queue and to a task. O9 lands
first: the other features add replicated records and need its gate.

| ID | Feature | Why | Size | ADR | Issue | State |
|---|---|---|---|---|---|---|
| O9 | Upgrade contract: format marker, cluster version, mixed-version tests | The features below add replicated records; today each would need its own switch | M | [0024](adr/0024-upgrade-contract.md) | #772 | v0.7.0 |
| Q1 | Topic policy is enforced | Four of the seven policy fields are stored and never applied | L | [0020](adr/0020-enforced-queue-policy.md) | #773 | v0.7.0 |
| Q2 | Pause, resume and purge a queue | There is no control over a queue during an incident | M | [0020](adr/0020-enforced-queue-policy.md) | #774 | v0.7.0 |
| Q3 | Task cancellation | A producer cannot stop a task it no longer wants | L | [0019](adr/0019-task-cancellation.md) | #775 | v0.7.0 |
| Q4 | In-flight caps per queue and per tenant | Nothing bounds how much of a queue runs at once | M | [0021](adr/0021-concurrency-limits-and-keys.md) | #776 | v0.7.0 |
| Q5 | Concurrency keys and ordering keys | Limits per key and order per key are left to each consumer | L | [0021](adr/0021-concurrency-limits-and-keys.md) | #777 | v0.7.0 |
| Q6 | Dispatch throttle per queue | A queue cannot protect the system behind it | S | [0021](adr/0021-concurrency-limits-and-keys.md) | #778 | v0.7.0 |
| Q7 | Tenant quotas, and rate limits that cover the streams | Limits are per token, HTTP only; queue depth is unbounded | M | [0021](adr/0021-concurrency-limits-and-keys.md) | #779 | v0.7.0 |
| Q8 | Task metadata and end-to-end trace context | A task has no labels, and its trace fields are never filled | M | [0017](adr/0017-v1-contract.md) | #780 | v0.7.0 |
| Q9 | List finished tasks; keep an attempt log | Finished tasks cannot be listed; a task has no history | M | [0020](adr/0020-enforced-queue-policy.md) | #781 | v0.7.0 |
| Q10 | Schedules v2: jitter, catch-up, overlap, run now | Consumers reimplement these around the cron rule | M | — | #782 | v0.7.0 |

## v0.8.0: operations

Released: [v0.8.0](https://github.com/osvaldoandrade/codeq/releases/tag/v0.8.0).

Tracking issue: #806.

What it takes to run a cluster in production.

| ID | Feature | Why | Size | ADR | Issue | State |
|---|---|---|---|---|---|---|
| O1 | TLS and mTLS on every listener | No listener can speak TLS, the Raft port included | M | [0022](adr/0022-transport-security.md) | #783 | v0.8.0 |
| O2 | Raft membership at runtime and leadership transfer | A cluster cannot grow, shrink or replace a node | L | [0023](adr/0023-cluster-operations.md) | #784 | v0.8.0 |
| O3 | Backup and restore | There is no way to recover a cluster that lost its quorum | M | [0023](adr/0023-cluster-operations.md) | #785 | v0.8.0 |
| O4 | Graceful drain | A restart costs an election and cuts streams without notice | M | [0023](adr/0023-cluster-operations.md) | #786 | v0.8.0 |
| O5 | Durable by default in Raft mode (breaking default) | Raft does not sync to disk unless told to | S | [0023](adr/0023-cluster-operations.md) | #787 | v0.8.0 |
| O6 | Helm chart for Raft clusters, published | The chart deploys one node and cannot form a cluster | M | — | #788 | v0.8.0 |
| O7 | Observability pack | Queue depth drifts; shipped alerts name a metric that does not exist | M | — | #789 | v0.8.0 |
| O8 | Admin audit trail | Administrative actions leave no record | M | — | #790 | v0.8.0 |

## v0.9.0: fan-out, clients and console

Released: [v0.9.0](https://github.com/osvaldoandrade/codeq/releases/tag/v0.9.0).

Tracking issue: #807.

The larger features, built on the contract of the earlier releases.

| ID | Feature | Why | Size | ADR | Issue | State |
|---|---|---|---|---|---|---|
| M1 | Fan-out topics with subscriptions | A message reaches one consumer only | L | [0025](adr/0025-fan-out-topics.md) | #791 | v0.9.0 |
| M2 | Retire queue-ready worker subscriptions (breaking) | A push hint that waiting claims no longer need | S | [0025](adr/0025-fan-out-topics.md) | #792 | v0.9.0 |
| M3 | Durable callbacks and lifecycle events | Pending callbacks are lost on restart | L | [0026](adr/0026-durable-callbacks-and-events.md) | #793 | v0.9.0 |
| C1 | OpenAPI 3.1 for `/v1` as the source of truth | Nothing describes the API to a machine | M | [0017](adr/0017-v1-contract.md) | #794 | v0.8.0 |
| C2 | Go SDK 1.0 and `pkg/adminclient` | The worker client does not renew leases or reconnect; no admin client | L | [0017](adr/0017-v1-contract.md) | #795 | v0.9.0 |
| C3 | gRPC v1 (breaking) | Unversioned packages; streams lack what HTTP has | M | [0017](adr/0017-v1-contract.md) | #796 | v0.9.0 |
| C4 | CLI parity with the admin API | The CLI has no command for most admin routes | M | — | #797 | v0.9.0 |
| U1 | Embedded web console | Operating a queue means writing `curl` commands | L | [0027](adr/0027-embedded-web-console.md) | #798 | v0.9.0 |

## v1.0.0: the release

Released: [v1.0.0](https://github.com/osvaldoandrade/codeq/releases/tag/v1.0.0).

Tracking issue: #808.

| ID | Feature | Why | Size | ADR | Issue | State |
|---|---|---|---|---|---|---|
| R1 | Final removals, and nothing kept for an earlier release | 1.0 carries one form of everything | M | [0029](adr/0029-a-release-stands-alone.md) | #799, #1020 | v1.0.0 |
| R2 | A release pipeline that can be trusted | The release workflow fails on every tag; installers verify nothing | M | — | #800 | v0.8.0 |
| R3 | Documentation that matches the product | The landing page, examples and many links describe what no longer exists | M | — | #801 | v1.0.0 |
| R4 | Resilience evidence | No test partitions a cluster, kills a node or fills a disk | L | — | #802 | v0.9.0 |
| R5 | Release candidates and the Sous gate | Exit criterion 6 | M | — | #803 | v1.0.0 |

## After 1.0

Planned, and deliberately not part of 1.0:

- TypeScript and Python SDKs, generated from the OpenAPI document.
- Workflows: chains, groups and dependencies between tasks.
- Delivery by push to an HTTP target.
- Delays shorter than one second.
- Changing the number of shards of a store that holds data.
- Payload encryption at rest.
- Priority aging and fairness between tenants.
- Artifacts in object storage.

## How this page changes

- An ADR moves from `Proposed` to `Accepted` in the pull request that
  settles its open questions. A feature whose ADR is not accepted is not
  started.
- A feature moves between releases by editing this page and the milestone
  of its issue in the same pull request.
