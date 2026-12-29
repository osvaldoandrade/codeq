# codeq

codeq is a task queue server written in Go. It persists tasks and hands them out to workers under a lease-based at-least-once contract, with Raft consensus for high availability.

[![Go Reference](https://pkg.go.dev/badge/github.com/osvaldoandrade/codeq.svg)](https://pkg.go.dev/github.com/osvaldoandrade/codeq)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![Issues](https://img.shields.io/github/issues/osvaldoandrade/codeq.svg)](https://github.com/osvaldoandrade/codeq/issues)

## What is codeq?

codeq is a durable, multitenant task queue server that delivers tasks at least
once over HTTP and gRPC. The same binary runs as one fast local process or a
replicated Raft cluster, with no external broker or database to operate.

| Mode          | Topology                          | Durability                       | Failure model                               |
|---------------|-----------------------------------|----------------------------------|---------------------------------------------|
| Single node   | 1 process, 1 Pebble DB            | WAL, synced every ~100 ms        | A crash loses the last ~100 ms of writes    |
| Multi-shard   | 1 process, N Pebble DBs           | Per-shard WAL, FNV-1a routing    | Same as single node, N× write parallelism   |
| Raft cluster  | 3 (or 5) processes, replicated FSM| Replicated log, synced on a majority before the answer | Tolerates `f = (N-1)/2` node failures; a crash of all nodes loses nothing |

What a write waits for before it is acknowledged depends on the mode. With Raft
it is on the disks of a majority, so a crash loses nothing that was acknowledged,
even when it hits every node at once. Without Raft it does not wait for the disk:
a sync follows within `syncIntervalMs` (100 ms), or within ten times what a sync
takes on your disk if that is longer. When the process is killed or the machine
loses its power, the writes since the last sync can be lost.

`fsyncOnCommit` changes either: `true` has a single node wait for its disk too,
and `false` lets a cluster answer before the disks have a write, which is faster
and can lose writes when a majority of the nodes crashes at once. Both settings
belong to `persistenceConfig`;
[storage safety](docs/storage-safety.md#when-an-acknowledged-write-is-on-the-disk)
says what each mode can lose.

A node is multi-shard when `numShards` in `persistenceConfig` is more than one.
Raft (`raft.enabled`) replicates each shard as its own Raft group, so the two
combine: three nodes with four shards run four groups of three voters.
[One node leads them all](docs/cluster-operations.md#one-leader-for-every-shard), so a
worker can ask any node over HTTP.

## Architecture

```mermaid
flowchart LR
    cli["codeq CLI"]
    prod["Go SDK<br/>producer"]
    work["Go SDK<br/>worker"]

    subgraph server["codeq server"]
        lease["lease table<br/>(in-memory)"]
        fsm["FSM → Pebble"]
    end

    data[("data directory<br/>Pebble LSM")]
    peer[("peer node")]

    cli -->|"HTTP :8080"| server
    prod -->|"gRPC :9092 stream"| server
    work -->|"gRPC :9091 stream"| server
    lease --- fsm --> data
    fsm <-->|"Raft :7000<br/>AppendEntries"| peer
```

Ports and protocols:

- `:8080` — HTTP/JSON API (Gin), used by the `codeq` CLI, curl, and dashboards
  ([reference](docs/api.md)).
- `:9092` — producer gRPC bidirectional stream (`internal/server/grpc/producer/server.go`).
  It is off until `producerStreamAddr` (`PRODUCER_STREAM_ADDR`) names the address.
- `:9091` — worker gRPC bidirectional stream (`internal/server/grpc/worker/server.go`).
  It is off until `workerStreamAddr` (`WORKER_STREAM_ADDR`) names the address.
  `codeq install`, the Compose files and the Helm chart set both, and
  [docs/streams.md](docs/streams.md) describes the two streams.
- `:7000` — Raft transport, with `raft.enabled` only. With `raft.muxEnabled` the
  shards share the port, told apart by a 4-byte big-endian group-ID prefix
  (`internal/raft/mux_transport.go`). Without it each shard has a port of its own,
  counted up from this one.

Each of the four can speak TLS, and speaks plaintext until it is given a
certificate. Raft is the exception: on an address that other machines can reach,
the server does not start with it in plaintext unless `raft.allowInsecure: true`
says that this is meant. How to give the listeners certificates, and how a cluster
that runs moves to TLS, is in
[docs/security/transport.md](docs/security/transport.md).

Health and version, on the HTTP port. They need no token and return no tenant
data:

- `GET /livez` — `200` whenever the process serves HTTP. It checks nothing
  else. Use it for liveness probes.
- `GET /readyz` — `200` when the node can serve its role, `503` otherwise. Every
  local Pebble shard must answer a read. In Raft mode every local shard group
  must also know a leader, itself or a peer, and the node must be a member with a
  vote that has caught up with the leaders since it started: the leader and the
  followers are all ready, and a node that has lost its leader, still lacks
  [a part of the log](docs/cluster-operations.md#a-node-that-is-not-ready), waits
  [to be added](docs/cluster-operations.md#add-a-node) or was removed is not. The
  answer takes at most one second, and its body names each check:
  `{"status":"ok","checks":[{"name":"storage","status":"ok"},{"name":"membership","status":"ok"},{"name":"raft","status":"ok"},{"name":"replication","status":"ok"}]}`.
  A `503` adds the `error` and `message` of every error response. Why a check
  failed is in the server log, and for `membership` and `replication` also in its
  `reason`. A node that [stops](docs/cluster-operations.md#stop-a-node) has the status
  `draining` and no checks. Use it for readiness probes.
- `GET /healthz` — the same answer as `/readyz`, for probes that already call
  it.
- `GET /version` — `version`, `commit`, `builtAt` and `goVersion` of the running
  binary, its [cluster version](docs/upgrading.md#the-cluster-version), and where it
  takes [streams](deploy/config/README.md#streams). The metric
  `codeq_build_info{version,commit,go_version}` reports the same build, and
  `codeq version` prints the build of the CLI.

Do not point a liveness probe at `/readyz` or `/healthz`: a Raft node without a
leader answers `503`, and restarting it does not give it one. In Raft mode a
node is ready only after it knows a leader, so the addresses the peers use to
reach one another must not depend on readiness (on Kubernetes, a headless
Service with `publishNotReadyAddresses: true`, which the
[Helm chart](helm/codeq/README.md) has). `GET /readyz/raft` is a
different, stricter probe: only a leader that has verified its quorum answers
`200` (see [docs/platform-topic-authority.md](docs/platform-topic-authority.md)).

The ports of the streams answer the
[health checks of gRPC](https://grpc.io/docs/guides/health-checking/), without a
token as well. A client asks about the node or about one service:

- Without a name the answer is about the node. It is `SERVING` while `/readyz` answers
  `200`. A node that is told to stop says `NOT_SERVING` at once, also to a client that
  watches.
- `codeq.worker.v1.WorkerStream` on `:9091` and `codeq.producer.v1.ProducerStream` on
  `:9092` are `SERVING` while a stream can work on this node. In a cluster the node has
  to lead a shard for that, so a load balancer that asks for the service sends its
  clients to the leader. **Do not name the service in a probe of a pod**: a follower
  would never be ready.

Both ports also have the reflection of gRPC. With it a tool such as `grpcurl` can list
the services and their messages.

Every write is committed to Pebble. The leases of the tasks in progress are also
in a table in memory, which a server reads back from Pebble after a restart.
With Raft enabled, the write is first proposed to the replicated log;
once a majority quorum acks, the FSM applies it to Pebble
(`internal/raft/fsm.go`). The same batch records which log entry it came from,
so a restarted node goes on from what its store holds
([storage safety](docs/storage-safety.md#restart-of-a-raft-voter)).

What is written to a Pebble store, Raft's log and vote included, goes through its
one `Writer` in `internal/storage/walsync`. It syncs each commit when
`fsyncOnCommit` is on, as it is with Raft. Otherwise it notes that the store has
unsynced commits, and one loop per process syncs the stores that have some. The
marker of the data directory and the cluster record are always synced and need no
`Writer`.

### Sharding

When `numShards` in `persistenceConfig` (the JSON object of
`PERSISTENCE_CONFIG`) is greater than 1, the repository routes each task to
shard `FNV-1a-64(taskID) % N`
(`shardOf` in `internal/storage/adapter/pebble/sharded_task_repository.go`). Each shard
owns its own Pebble DB, its own WAL, and its own group-commit coalescer. This
buys write parallelism on multi-core hardware without crossing the network.

Choose the number before the first start. It decides where every task is
stored, so a server refuses to start on a data directory that was created with
another number ([the data directory](docs/upgrading.md#the-data-directory)).

### Backup and restore

`codeq admin backup -o codeq.tar` writes everything a running cluster stores to one
file and checks it. `codeq-server restore --from codeq.tar --data-dir <dir>` makes
the data directory of a node from it, which starts alone or as the first node of a
new cluster. This is also the way from a single node to a cluster. The file is not
encrypted and holds every payload.
[docs/recovery.md](docs/recovery.md) has the steps, says what comes back, and what
to do when nodes are lost.

### Group commit

Both the Pebble layer and the Raft FSM batch concurrent writes. The writes of a
batch are committed together, and where a commit waits for the disk they share
the wait:

- The Pebble coalescer merges up to **64** in-flight batches per commit
  (`maxMergeBatch`, `commitChanBuf = 1024` in
  `internal/storage/adapter/pebble/db.go`).
- The Raft apply loop is the single owner of `raft.Apply`; it drains up to
  **128** queued batches, merges them with `SetRepr`, and replays them in one
  `raft.Apply` call (`raftMergeBatch` and `applyLoop` in `internal/raft/db.go`).
  This coalescing recovered 30–50% of Raft throughput, measured with
  `fsyncOnCommit: false`.

Bigger batches raise tail latency for the first caller in a batch but lift
steady-state throughput.

The tasks of one request need no merging. `POST /tasks/batch`, a `CreateTaskBatch`
on the producer stream, a batch claim and a batch of results make one write for each
shard they touch, not one for each task
([what that saves](docs/performance.md#a-cluster-with-and-without-the-syncs)).

## Deployment modes and measured throughput

The figures come from benchmarks in this repository, which run the nodes, the
producers and the workers in one process on one machine. They depend on that
machine, so run them on yours: [docs/performance.md](docs/performance.md) says how,
what each of them does, and what other disks and more shards change. A task counts
when it was created, claimed and completed. All modes have one shard:

| Mode                     | `fsyncOnCommit`   | Runner, 4 processors | Linux box, 12 cores |
|--------------------------|-------------------|----------------------|---------------------|
| Single node, gRPC stream | `false` (default) | **16,200 tasks/s**   | **76,639 tasks/s**  |
| 3-node Raft, gRPC stream | `true` (default)  | **6,100 tasks/s**    |                     |
| 3-node Raft, gRPC stream | `false`           | **6,400 tasks/s**    | **~9–10k tasks/s**  |
| 3-node Raft, HTTP REST   | `true` (default)  | **1,900 tasks/s**    |                     |
| 3-node Raft, HTTP REST   | `false`           | **3,900 tasks/s**    | **~3.9k tasks/s**   |

The runner is one of GitHub's (`ubuntu-latest`, Intel Xeon Platinum 8573C, 16 GB of
memory, a sync takes 0.5 to 1 ms), measured on 2026-12-25. The Linux box was measured
in May 2026. Its two gRPC figures leave the completion out: the workers of those
benchmarks sent completions without a result then, and the server refused them. The
benchmarks complete their tasks now, so the two columns cannot be compared.

Raft costs more than half of the throughput of a single node: every write goes to a
majority over `:7000`, and each node writes it twice, to the replicated log and to
the state. By default it also waits for three syncs, one after the other. Requests
that are under way at the same time share them, so they cost little over gRPC, where
the benchmark has hundreds, and half of the throughput over HTTP, where it has 32
clients that wait for each answer. Three nodes on one drive are the worst case for
that drive, because their syncs wait for each other. On a slower disk more is lost:
where a sync took 1.2 to 1.5 ms, 71% of the throughput was left over gRPC and 30% over
HTTP ([the table](docs/performance.md#a-cluster-with-and-without-the-syncs)).

Pick Raft when you need fault tolerance (`f = 1` with `N = 3`); pick single-node,
optionally sharded, when you need the most throughput on one box.

## When to use codeq

- You want claim/lease/retry/DLQ semantics, not a raw log.
- You want one binary and one disk directory, no broker.
- You need either single-node throughput **or** a small replicated cluster, not
  both at once.
- You speak Go, or are happy talking HTTP from any language.

## Quick start

Install the CLI, then generate and launch a Pebble-backed stack:

```bash
curl -fsSL https://raw.githubusercontent.com/osvaldoandrade/codeq/main/install.sh | sh
codeq install --execute
```

`codeq install` writes a Docker bundle (defaulting to the prebuilt
`ghcr.io/osvaldoandrade/codeq-service` image), and `--execute` runs
`docker compose up` for you. The server comes up on `http://localhost:8080` and
keeps its data in a Docker volume. It takes the [gRPC streams](docs/streams.md) of
workers on port 9091 and those of producers on 9092. If another program has one of
these ports, name a free one in `codeq-install/.env`. This is a development stack:
the producer token and the worker token are both `dev-token`. `codeq` uses them from
then on, so [its commands](docs/cli.md), such as `codeq queue list`, talk to this server.

Create a task over HTTP:

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks \
  -H 'Authorization: Bearer <producer-token>' \
  -H 'Content-Type: application/json' \
  -d '{"command":"GENERATE_MASTER","payload":{"jobId":"j-123"},"priority":3}'
```

Claim a task:

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks/claim \
  -H 'Authorization: Bearer <worker-token>' \
  -H 'Content-Type: application/json' \
  -d '{"commands":["GENERATE_MASTER"],"leaseSeconds":120,"waitSeconds":10}'
```

A claim is for the `commands` it names. Without any it is for the ones in the
`eventTypes` of the worker's token. `*` there names none, so such a worker has to
name them.

`waitSeconds` (up to 30) holds the request while there is nothing to claim. A
claim that waits does not poll: it is answered as soon as a task becomes ready
or a delayed task is due, and with `204` when the time is up. On the worker
stream a `Ready` waits for as long as the worker keeps its side of the stream
open.

`POST /v1/codeq/tasks/claim/batch` takes a `count` too, and answers with up to
that many `tasks`. With `waitSeconds` it waits for a first one and then takes what
is there.

Report progress while holding the lease (any JSON value up to 64 KiB, kept
across retries and returned by `GET /v1/codeq/tasks/<id>`):

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks/<id>/progress \
  -H 'Authorization: Bearer <worker-token>' \
  -H 'Content-Type: application/json' \
  -d '{"progress":{"processed":250,"total":1000}}'
```

Submit a result:

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks/<id>/result \
  -H 'Authorization: Bearer <worker-token>' \
  -H 'Content-Type: application/json' \
  -d '{"status":"COMPLETED","result":{"ok":true}}'
```

`result` is a JSON object and optional: `{"status":"COMPLETED"}` completes a
task that has nothing to report. `GET /v1/codeq/tasks/<id>/result` then shows the
outcome without a `result`, and the callback to the task's `webhook` has
`"result":null`. A worker ends a task that no other run can help with
`{"status":"FAILED","error":"..."}`. That needs the `error`, and the task is
dead-lettered.

The [API reference](docs/api.md) has every route, with its parameters, its
answers and their error codes. For every route of an administrator, such as the ones
below, there is also [a command](docs/cli.md#requests-and-scopes) of `codeq`.

### Give each worker a name

A claimed task shows who holds it in `workerId`. That is the subject of the token, so
processes that share a token are one worker, and each can extend or end the leases
of the others. Give every process a name to tell them apart:

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks/claim \
  -H 'Authorization: Bearer <worker-token>' \
  -H 'X-Worker-Id: renderer-7f9c4d5b6-x2x9k' \
  -H 'Content-Type: application/json' \
  -d '{"commands":["GENERATE_MASTER"],"leaseSeconds":120,"waitSeconds":10}'
```

Send the same `X-Worker-Id` with every request about the task. A process that
stood still until its lease was over then hears `not_lease_owner` once another one
has the task, and stops. The name of the host or the pod is a good one. It means
what `worker_id` means on the worker stream.

### Deliveries, and giving a task back

A claim is one delivery of the task. `attempts` is the number of the delivery
in hand, and `maxAttempts` is how many deliveries the task gets: set it on the
create, or on the [topic](#queue-topic-administration) of the queue, or leave it
to the server (`maxAttemptsDefault`, 5). A worker that does not finish a task
gives it back:

| Call | When | The delivery | The task |
|---|---|---|---|
| `POST /tasks/<id>/nack` | the run failed | counts | waits `delaySeconds`; after its last delivery it is dead-lettered |
| `POST /tasks/<id>/defer` | the task did not run: no free slot, a busy dependency | does not count | waits `delaySeconds` |
| `POST /tasks/<id>/abandon` | the worker shuts down | does not count | can be claimed at once |

A lease that runs out counts like a nack, and the [server chooses the
delay](#the-delay-that-the-server-chooses).
Until the server has taken the task back its worker can still submit the result.
After that the result is refused with `task_not_in_progress`.
A `nack` with `"retryable": false` dead-letters the task at once, whatever its
attempts: use it when no other run can help. Its `reason` is then the `error`
of the task, as it is after a last delivery.

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks/<id>/defer \
  -H 'Authorization: Bearer <worker-token>' \
  -H 'Content-Type: application/json' \
  -d '{"delaySeconds":30,"reason":"no free slot"}'
```

```json
{"status":"deferred","delaySeconds":30,"deferrals":1}
```

`delaySeconds` 0, or none, makes the task claimable at once, and a delay over
the server's `backoffMaxSeconds` is shortened to it. A `nack` with
`"backoff": true` leaves the [delay to the
server](#the-delay-that-the-server-chooses); `delaySeconds` must then be 0 or
absent. The answer has the delay that was applied. `defer` and `nack` need the
scope `codeq:nack`.

A claim that does not reach its worker is given back by the server, as if the
worker had deferred it without a delay: when the caller of `/tasks/claim` or
`/tasks/claim/batch` hangs up, or a worker stream ends, before the tasks are
sent. This is best effort. An answer lost on the network is not noticed, and
its tasks come back when their leases end.

A task counts how often it came back unused in `deferrals`. It may do so
`maxDeferrals` times: set it on the create, or leave it to the server
(`maxDeferralsDefault`, 1000). After that `defer` and `abandon` count like a
nack: `defer` answers `requeued` instead of `deferred`, and a task that is
dead-lettered this way (`dlq`) has the error `MAX_DEFERRALS`. A deferral never
moves `expiresAt`.

A server older than v0.6.0 answers `404` on `/defer` without the error code
`task_not_found`. A client that has to work with both falls back to `nack`.

#### The delay that the server chooses

After an expired lease, and after a `nack` with `"backoff": true`, the server
computes the delay from the `retry` of the [topic](#queue-topic-administration).
Without one it takes its own `backoffPolicy`, `backoffBaseSeconds` and
`backoffMaxSeconds`. `n` is the `attempts` of the task, which is 1 after its
first delivery:

| `policy` | Seconds until the task can be claimed again |
|---|---|
| `fixed` | `baseSeconds` |
| `linear` | `baseSeconds` × n |
| `exponential` | `baseSeconds` × 2ⁿ: twice `baseSeconds` after the first delivery, four times after the second |
| `exp_full_jitter` | a random number from 0 to the one of `exponential` |
| `exp_equal_jitter` | a random number from half of that one to all of it |

It is never more than `maxSeconds`. The server has `exp_full_jitter` with 5 and
900 unless it is configured otherwise. A task with five attempts then waits at
most 10, 20, 40 and 80 seconds, and after its fifth delivery it is dead-lettered.

### Cancel a task

Whoever may create a task may withdraw it:

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks/<id>/cancel \
  -H 'Authorization: Bearer <producer-token>' \
  -H 'Content-Type: application/json' \
  -d '{"reason":"the user closed the export"}'
```

The answer is `200` with the task. The `reason` is optional. A producer with a gRPC
stream sends a `CancelTask` on it, and the ack has the `status` of the task.

A task that waits, ready or delayed, ends at once. Its status is `CANCELLED`, its
`error` is the reason, its result says the same, and the result callback is sent.
No worker gets it.

A task that a worker holds stays with the worker. It is still `IN_PROGRESS`, with
the new fields `cancelRequestedAt` and `cancelReason`, and the worker is told to
stop: the answer to each heartbeat and progress report has
`"cancelRequested": true`, and the worker stream pushes a `TaskCancel`. The lease
keeps its length. How the task ends is up to the worker:

| The worker | The task ends |
|---|---|
| submits a result with the status `CANCELLED` | `CANCELLED` |
| was done already and submits `COMPLETED` or `FAILED` | as submitted |
| nacks, defers or abandons it | `CANCELLED`, and is not delivered again |
| lets the lease run out | `CANCELLED`, and is not delivered again |

A worker that sends no heartbeats and uses no stream does not hear of the request
and finishes as usual.

Canceling a task again answers `200` and changes nothing. One that has completed
or failed answers `409 task_already_finished`. A failed task is a dead letter:
[`DELETE`](#dead-letter-administration) removes it. A cancelled task is no dead
letter. It is kept for the `retentionSeconds` of its
[topic](#queue-topic-administration), like a completed one. Meanwhile a create
under its ID returns it, and
[`state=cancelled`](#list-the-tasks-of-a-queue-state) lists it.

A token with the scope `codeq:tasks:cancel` cancels every task of its tenant, also
of the reserved commands it may not create. In a Raft cluster the route turns on
by itself at [cluster version](docs/upgrading.md#the-cluster-version) 2, when no
node runs a release before v0.7.0 any more; until then it answers `503`
`feature_unavailable`. See [ADR 0019](docs/adr/0019-task-cancellation.md).

### See how the attempts of a task ended

A task remembers its last ten attempts in `attemptLog`, the oldest first.
`GET /v1/codeq/tasks/<id>` and the listings show it; a worker does not get it
with its claim:

```json
"attemptLog": [
  {"n": 1, "workerId": "worker-7", "claimedAt": "2026-12-25T10:00:00.2Z",
   "endedAt": "2026-12-25T10:00:03.7Z", "outcome": "nack", "error": "no disk"},
  {"n": 2, "workerId": "worker-3", "claimedAt": "2026-12-25T10:00:09.1Z",
   "endedAt": "2026-12-25T10:00:21.4Z", "outcome": "completed"}
]
```

| `outcome` | How the attempt ended |
|---|---|
| `completed`, `failed` | the worker submitted a result with that status; `error` is the one of the result |
| `nack` | the worker gave the task back because its run failed; `error` is the `reason` |
| `deferred` | the worker gave the task back without running it; `error` is the `reason`, or `UNDELIVERED` when the claim did not reach the worker and the server took it back |
| `abandoned` | the worker gave up the task |
| `lease_expired` | the lease ran out |
| `cancelled` | the task was cancelled while the worker held it; `error` is the `reason` with which the worker gave it back, or else the one of the task |

`n` is what `attempts` was during the attempt. An attempt that did not count
gives its number to the next one, and a requeue from the dead-letter queue
starts again at 1 and keeps the log. An `error` over 1 KiB is cut in the log. A
task in progress shows since when in `claimedAt`, and a finished one when it
ended in `finishedAt`. All of this starts at
[cluster version](docs/upgrading.md#the-cluster-version) 2, when every node runs
v0.7.0; an attempt that was claimed before has no `claimedAt`.

### Hear how a task ended

A producer that does not want to wait for the result names a `webhook` on the
create. When the task ends, codeQ posts an event to it:

```json
{"id": "evt-9f2c51d07a3be846-4f0c…", "type": "task.completed",
 "occurredAt": "2026-12-25T10:00:21.4Z", "tenantId": "acme",
 "task": {"id": "4f0c…", "command": "GENERATE_MASTER", "status": "COMPLETED",
          "attempts": 1, "deferrals": 0, "metadata": {}},
 "result": {"ok": true}, "error": "", "artifacts": []}
```

`type` is `task.completed`, `task.failed`, `task.dead_lettered`, `task.cancelled`
or `task.expired`. The commit that ends the task stores the callback too, so a
restart or a change of the leader does not lose it. codeQ sends it until the receiver
answers `2xx`, for 24 hours at most. It can arrive more than once, always with the
same `id`. An admin, or a token with `codeq:dlq:manage`, can list the callbacks that
were given up, and have one sent again:

```bash
curl 'http://localhost:8080/v1/codeq/admin/callbacks?state=failed' \
  -H 'Authorization: Bearer <admin-token>'

curl -X POST http://localhost:8080/v1/codeq/admin/callbacks/<event-id>/redeliver \
  -H 'Authorization: Bearer <admin-token>'
```

In a Raft cluster this turns on by itself at
[cluster version](docs/upgrading.md#the-cluster-version) 4, when no node runs a
release before v0.9.0 any more. Until then the callbacks are kept in memory, and
their body is the one of v0.8. [docs/callbacks.md](docs/callbacks.md) has the
headers, how to check the signature, and the settings for the attempts.

### Errors and limits

Every error response has the same body, with a stable code to match on and a
text for people:

```json
{"error": "task_not_in_progress", "message": "this task is not in progress"}
```

The gRPC streams refuse with the same codes.
[docs/errors.md](docs/errors.md) lists the codes, with their status and which
requests are safe to send again.

The server refuses a request over one of its limits: a body of a create or a
result over 1 MiB, a delay over 30 days, a lease over 12 hours, or a batch of
more than 100 creates, 100 results or 10 claims. Each limit is a setting of the
`limits` group; [docs/limits.md](docs/limits.md) lists them and the rule for
command names. It also has the quotas and the rate limits, which bound what one
tenant keeps on the server and how many requests it sends. They are off until
you set them.

### What a token may do

The tenant in a token says whose tasks it works on, and its scopes say which
routes it may call. Creating, reading and canceling tasks needs no scope. A
worker needs one scope for each operation, such as `codeq:claim`, and the list of
commands it may claim in `eventTypes`. One token may create tasks and work on
them. The administrative routes below need `codeq:admin`, or the scope of their
group, such as `codeq:schedules:manage`.
[docs/security/scopes.md](docs/security/scopes.md) lists every scope and the
routes it opens.

### Repeat a create safely

When the answer to a create gets lost, nobody knows whether the task exists. Give the
create an `idempotencyKey`, and send it again until an answer comes: the first create
with a key makes the task, and the others return it.

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks \
  -H 'Authorization: Bearer <producer-token>' \
  -H 'Content-Type: application/json' \
  -d '{"command":"SEND_INVOICE","payload":{"invoiceId":"42"},"idempotencyKey":"invoice-42"}'
```

The server remembers a key as long as it keeps the task: until the task finishes, and
then for the `retentionSeconds` of its [topic](#queue-topic-administration), which is
24 hours without a topic and 14 days for a dead letter. After that, or after somebody
deleted the task, a create with the key makes a new task.

A key counts for all commands of the tenant, so let it say what it is for. With a
token for a single event type it counts only among the tasks of that type.
`idempotencyKey` is also accepted per item in `POST /tasks/batch` and on the producer
stream, and cannot be combined with `deduplicationKey` or `taskId` (`400`).

### Deduplicate while a task waits

Give creates that should collapse the same `deduplicationKey`. While a task of
the same tenant, command and key is still waiting (ready or delayed), a create
returns that task instead of enqueuing another; once a worker claims it, the
next create enqueues a new task.

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks \
  -H 'Authorization: Bearer <producer-token>' \
  -H 'Content-Type: application/json' \
  -d '{"command":"SYNC_CHANNEL","payload":{"channelId":"c-7"},"deduplicationKey":"sync:c-7"}'
```

The first create wins: a joined create's payload, priority and schedule are
discarded. `deduplicationKey` is also accepted per item in `POST /tasks/batch`
and on the producer stream, and cannot be combined with `idempotencyKey`
(`400`). See [ADR 0004](docs/adr/0004-deduplicate-waiting-tasks.md).

### Name the task yourself

Pass `taskId` to create the task under your own identifier and read it back
by it later. Creating an ID that already exists returns that task to its own
tenant, so a retried create is safe. Another tenant gets `409`
`task_id_conflict` and no task.

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks \
  -H 'Authorization: Bearer <producer-token>' \
  -H 'Content-Type: application/json' \
  -d '{"command":"EXPORT","payload":{"exportId":"42"},"taskId":"ws-1.export-42"}'
curl http://localhost:8080/v1/codeq/tasks/ws-1.export-42 -H 'Authorization: Bearer <producer-token>'
```

IDs have 1–200 characters from `[A-Za-z0-9._:@+-]` and start with a letter or
digit. If you make one up, let it begin with the time, as a UUID of version 7
does: the server has
[less to do](docs/performance.md#ids-that-begin-with-the-time) when tasks of the
same time lie side by side. The IDs that it makes up itself begin with the time
too.

`taskId` is also accepted per item in `POST /tasks/batch` and on the
producer stream. It cannot be combined with `idempotencyKey` or
`deduplicationKey` (`400`). Together with a
[`concurrencyKey`](#limit-and-order-the-tasks-of-a-key) it needs a server with a
single shard. See [ADR 0008](docs/adr/0008-client-chosen-task-ids.md).

### Put metadata on a task

`metadata` is a map of strings next to the payload: an owner, a kind, a
correlation ID. The server stores it and does not interpret it.
`GET /tasks/<id>`, every claim, the listings and the worker stream return it
with the task, so a worker reads it without parsing the payload, and a listing
can be [filtered by it](#list-the-tasks-of-a-queue-state).

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks \
  -H 'Authorization: Bearer <producer-token>' \
  -H 'Content-Type: application/json' \
  -d '{"command":"SEND_INVOICE","payload":{"invoiceId":"42"},"metadata":{"owner":"billing","kind":"invoice"}}'
```

A task has at most 16 entries. A key has 1–64 characters from
`[A-Za-z0-9._:@+-]`, a value has at most 256 bytes, and keys that start with
`codeq.` are reserved for the server. Any other create answers
`400 invalid_request`. The metadata of a task never changes: retries and a
requeue from the dead-letter queue keep it, and a create that returns an
existing task leaves that task as it is. `metadata` is also accepted per item in
`POST /tasks/batch` and on the producer stream.

### Follow a trace through the queue

A task keeps the [W3C trace context](https://www.w3.org/TR/trace-context/) of
the request that created it. Send the `traceparent` header with the create, as
any traced client does, or name the context in the fields `traceParent` and
`traceState` of the task; the fields win over the headers. A producer stream has
no headers for each task, so there the fields `trace_parent` and `trace_state`
are the only way. A `traceParent` that is not valid is ignored.

The claimed task has both values, over HTTP and on the worker stream. A worker
continues the trace by making its span a child of them. The Go worker client
does that by itself: once the program has set a tracer provider
(`otel.SetTracerProvider`), each call of the handler runs in a span named
`codeq.task.handle`, and the context the handler gets carries it. The result
callback carries the trace on in its own `traceparent` header.

The spans of a worker follow the sampling decision of the trace, as they do
behind any traced service: with the default sampler of OpenTelemetry a worker
records the tasks whose trace was sampled where it began.

None of this needs `tracingEnabled`. With that setting the server also exports
spans of its own, and a task whose create names no trace context hangs below the
server's span of that request.

### Queue topic administration

A topic is the policy of the queue with its name: it governs the tasks of its
tenant that have the name as their command, in upper or lower case. An
authenticated admin can reconcile it. The tenant comes only from the validated
token; codeq stores the physical identifier as `<tenant>.<topicName>`.

```bash
curl -X PUT http://localhost:8080/v1/codeq/admin/topics/payments-events \
  -H 'Authorization: Bearer <admin-token>' \
  -H 'Content-Type: application/json' \
  -d '{"priorityTiers":[1,3,5],"maxAttempts":5,"retry":{"policy":"exponential","baseSeconds":10,"maxSeconds":600},"deadLetterTopicRef":"payments-events-dlq","retentionSeconds":604800}'
```

| Field | What it does | Without it |
|---|---|---|
| `priorityTiers` | The priorities a task may have, within 0 to 9. A create with another one answers `400` `invalid_request`. A create without a priority has 0. | Required |
| `maxAttempts` | How many deliveries a task gets whose create does not say, 1 to 100. | Required |
| `retry` | How long a task waits after its lease ran out, or after a `nack` with `"backoff": true`: [the table of the policies](#the-delay-that-the-server-chooses). | The backoff of the server |
| `retentionSeconds` | How long a finished task and its result are kept, counted from when it finished. | 24 hours |
| `dlqRetentionSeconds` | The same for a dead-lettered task. | 14 days |
| `deadLetterTopicRef` | The topic whose queue gets a new task for each one that is [dead-lettered](#dead-letter-topics). | None |
| `maxConsumers`, `maxDispatchPerSecond`, `dispatchBurst` | How many tasks are [in progress at once](#limit-how-much-of-a-queue-runs-at-once), and how many are delivered per second. | No limit |
| `maxInFlightPerKey`, `ordered` | How many tasks with the same [`concurrencyKey`](#limit-and-order-the-tasks-of-a-key) are in progress at once, and whether they run one at a time in the order of their creation. | One of each key, in no promised order |

A queue without a topic works by the last column, with the priorities 0 to 9
and the `maxAttemptsDefault` of the server. A changed policy applies at once,
also to the tasks that wait and to the ones that have finished. Two things stay:
a task keeps the `maxAttempts` it was created with, and a schedule goes on with
the priority it was stored with. Topics with `absoluteExpiry` have rules of
their own for retention and dead letters, see
[docs/absolute-expiry.md](docs/absolute-expiry.md).

All of this needs [cluster version](docs/upgrading.md#the-cluster-version) 2,
which a cluster reaches when every node runs v0.7.0. Below it a topic only has
the effects of absolute expiry, `deadLetterTopicRef` is required, and a `PUT`
with `retry`, `dlqRetentionSeconds`, `maxDispatchPerSecond`, `maxInFlightPerKey` or
`ordered` answers `503` `feature_unavailable`.

`PUT` is idempotent: the first write returns `201`, an identical replay returns
`200` without changing the version, and a policy update increments the version.
`GET /v1/codeq/admin/topics/{topicName}` reads the stored policy, also for a token
with `codeq:queues:read`. Destructive removal requires
`DELETE ...?deletionPolicy=Delete`; omitting the explicit policy returns `400`.

The catalog is durable in Pebble. In Raft mode, topic
writes flow through the shard-0 replicated FSM, followers forward writes
in-process to the leader, at its address in `RAFT_PEER_HTTP_ADDRS` or the one it was
[added with](docs/cluster-operations.md#the-addresses-of-the-nodes) (never `307`; `503`
`leader_unavailable` when no such leader is known within two seconds; `504`/`502` without
`Retry-After` when the outcome of the write is unknown, see
[docs/errors.md](docs/errors.md)), and snapshots include the catalog. While a
node of the cluster still runs a release before v0.7.0, topic operations answer
`503` `feature_unavailable`; they turn on by themselves at
[cluster version](docs/upgrading.md#the-cluster-version) 1.

#### List the topics

An admin, or a token with `codeq:queues:read`, can page through the topics of its
tenant in the order of their names:

```bash
curl 'http://localhost:8080/v1/codeq/admin/topics?limit=50' \
  -H 'Authorization: Bearer <admin-token>'
```

The response is `{"topics":[…],"nextCursor":"…"}`, with every topic as `GET` of it
returns it, `version` included. Pass `cursor=<nextCursor>` to get the next page
until `nextCursor` is absent. `limit` defaults to 100 (max 500). Another parameter,
or one that is given twice, answers `400` `invalid_request`.

You can create and delete topics while a client goes from page to page. A topic that
is there all the time is on exactly one page.

A node of a cluster answers with its own copy of the catalog. That of a follower is
a moment behind the leader, and further behind for as long as the two are cut off
from each other. The listing of a follower can therefore miss a topic that was just
created, still have one that was deleted, and show the policy before a change. When
that matters, ask the leader of the first shard: `GET /v1/codeq/raft/status` names it
under `shardIdx` 0. A node that has to load a snapshot first, because it was away for
long, or to [apply its log again](docs/storage-safety.md#restart-of-a-raft-voter)
answers `503` `leader_unavailable` until it has the whole catalog.

### Publish to several consumers

A task goes to one worker. When billing, search and audit all need every order, give
the topic a subscription for each of them, and publish the order once:

```bash
curl -X PUT http://localhost:8080/v1/codeq/admin/topics/orders \
  -H 'Authorization: Bearer <admin-token>' \
  -H 'Content-Type: application/json' \
  -d '{"priorityTiers":[0],"maxAttempts":5}'
curl -X PUT http://localhost:8080/v1/codeq/admin/topics/orders/subscriptions/billing \
  -H 'Authorization: Bearer <admin-token>' \
  -H 'Content-Type: application/json' \
  -d '{"priorityTiers":[0],"maxAttempts":5,"filter":{"metadata":{"region":"eu"}}}'
curl -X POST http://localhost:8080/v1/codeq/topics/orders/publish \
  -H 'Authorization: Bearer <producer-token>' \
  -H 'Content-Type: application/json' \
  -d '{"messageId":"order-4711","payload":{"total":12},"metadata":{"region":"eu"}}'
```

A subscription is a queue with a policy of its own, here `orders:billing`, and gets a
task for each message. So a consumer that is slow or fails holds up none of the
others. A publish that is repeated with the same `messageId` stores nothing twice.
`POST /v1/codeq/tasks` still creates one task in the queue that it names.
[docs/subscriptions.md](docs/subscriptions.md) describes the filters, what a repeat
does and what to do when a publish fails. All of this needs
[cluster version](docs/upgrading.md#the-cluster-version) 4.

### Limit how much of a queue runs at once

`maxConsumers` in the policy of a topic is the most tasks of its queue that may
be in progress at once, and `limits.tenantMaxInFlight` in the configuration is
the same for all queues of a tenant together. `maxDispatchPerSecond` is how many
tasks of the queue are delivered per second, with a burst of `dispatchBurst` after
a quiet time. A claim over a limit is not refused: it waits, and is woken when the
limit allows its task.
`GET /v1/codeq/admin/queues/{command}` shows the tasks in progress next to the
limits. [docs/dispatch-limits.md](docs/dispatch-limits.md) describes what counts,
and how the limits behave in a cluster.

### Limit and order the tasks of a key

Tasks of a queue can share a `concurrencyKey`, for example the customer they work
for. At most `concurrencyLimit` of them are then in progress at once:

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks \
  -H 'Authorization: Bearer <producer-token>' \
  -H 'Content-Type: application/json' \
  -d '{"command":"sync-account","payload":{"page":1},"concurrencyKey":"account-42","concurrencyLimit":2}'
```

Without a `concurrencyLimit` the `maxInFlightPerKey` of the topic applies, and
without that a key runs one task at a time. The other tasks of the key wait. They
hold up no other key, and no worker has to give a task back.

With `"ordered": true` in the policy of the topic, the tasks of a key run one at a
time in the order of their creation, and one that failed is tried again before the
ones behind it.
[docs/dispatch-limits.md](docs/dispatch-limits.md#tasks-that-share-a-key) has the
rules. Both need [cluster version](docs/upgrading.md#the-cluster-version) 2; below it
a create with a `concurrencyKey` answers `503` `feature_unavailable`.

### List the queues

An admin, or a token with `codeq:queues:read`, can list the queues of its tenant:

```bash
curl http://localhost:8080/v1/codeq/admin/queues \
  -H 'Authorization: Bearer <admin-token>'
```

```json
{
  "queues": [
    {
      "command": "generate_master", "ready": 12, "delayed": 0, "inProgress": 20, "dlq": 1,
      "readyByPriority": [{"priority": 3, "count": 12}], "paused": false, "inFlight": 20
    }
  ]
}
```

Each entry says what `GET /v1/codeq/admin/queues/{command}` says about the queue. A
queue is in the list as long as it has a task that waits, runs or lies in the
dead-letter queue, and while it is [paused](#pause-resume-and-purge-a-queue). The
queues come in the order of their names, which are in lower case.

`limit` defaults to 100 (max 500). A page that is not the last one has a
`nextCursor`: pass `cursor=<nextCursor>` to get the next page. A queue that is there
all the time is on one page exactly, whatever else comes and goes meanwhile. For
every page the server looks for all queues of the tenant, and counts the tasks of
those on it.

### List the tasks of a queue state

An admin, or a token with `codeq:queues:read`, can page through the tasks of one
queue state of its tenant — `ready` (claim order), `delayed`, `inProgress` or
`dlq` — and through the ones that finished as `completed`, `failed` or
`cancelled`:

```bash
curl 'http://localhost:8080/v1/codeq/admin/queues/GENERATE_MASTER/tasks?state=inProgress&limit=100' \
  -H 'Authorization: Bearer <admin-token>'
```

The response is `{"tasks":[…],"nextCursor":"…"}`; pass `cursor=<nextCursor>`
to get the next page until `nextCursor` is absent. `limit` defaults to 100
(max 500). A page can hold fewer tasks than that, or none, and still have a
`nextCursor`. See [ADR 0005](docs/adr/0005-list-tasks-by-queue-state.md).

Finished tasks come in the order they finished in, the last ones first and to
the second. `failed` shows the tasks of `dlq` in that order, because every
failed task is dead-lettered. They are listed until retention removes them. The
completed and the cancelled tasks of a topic with absolute expiry are not listed,
because they leave nothing behind
([ADR 0012](docs/adr/0012-acknowledged-absolute-tasks-leave-nothing.md)). The
three states answer `503` `feature_unavailable` below
[cluster version](docs/upgrading.md#the-cluster-version) 2, and tasks that
finished before the cluster reached it are not listed.

The listing costs one more entry in the store for each finished task until
retention removes it. With the time it finished and the log of a single attempt
that is about 300 bytes per task.

`metadata.<key>=<value>` lists only the tasks with that
[metadata](#put-metadata-on-a-task), in every state. Repeat it with other keys to
narrow the listing: a task has to match all of them, exactly. Percent-encode a
`+` or a `%` in a key or a value.

```bash
curl 'http://localhost:8080/v1/codeq/admin/queues/SEND_INVOICE/tasks?state=dlq&metadata.owner=billing&metadata.kind=invoice' \
  -H 'Authorization: Bearer <admin-token>'
```

No index knows the metadata. The server reads the tasks of the state one after
the other and keeps those that match, at most 5,000 in one request. A filtered
page can therefore hold fewer than `limit` tasks, or none, and still have a
`nextCursor`: only its absence ends the listing. Walking a queue of a million
tasks takes 200 requests and reads each task once, whatever matches, so filter
a dead-letter queue or a queue of moderate depth rather than polling a deep
one.

### Pause, resume and purge a queue

An admin, or a token with `codeq:queues:manage`, can hold back the tasks of a
command while its producers go on, and can delete the tasks that wait:

```bash
# Pause. The body is optional.
curl -X POST http://localhost:8080/v1/codeq/admin/queues/GENERATE_MASTER/pause \
  -H 'Authorization: Bearer <admin-token>' \
  -H 'Content-Type: application/json' \
  -d '{"reason":"the image service is down"}'

# Resume.
curl -X POST http://localhost:8080/v1/codeq/admin/queues/GENERATE_MASTER/resume \
  -H 'Authorization: Bearer <admin-token>'

# Delete up to `limit` waiting tasks (default 100, max 1000) of one state:
# ready, delayed or dlq.
curl -X POST 'http://localhost:8080/v1/codeq/admin/queues/GENERATE_MASTER/purge?state=ready&limit=500' \
  -H 'Authorization: Bearer <admin-token>'
```

The queue is the one of the token's tenant. It needs no topic, and the queue of
another tenant with the same command is not touched.

While a queue is paused, claims and streams find it empty. Creates, schedules
and delayed tasks go on, until the queue is full if it has a
[quota](docs/limits.md#quotas), and a worker that holds a task can finish it. The
pause lasts until somebody resumes the queue, through restarts and changes of
leader.
A claim that waits gets a task as soon as the queue is resumed.
`GET /v1/codeq/admin/queues/GENERATE_MASTER` shows `paused`, `pausedAt`,
`pausedBy` (the subject of the token) and `pauseReason`. Both calls can be
repeated: to pause a paused queue answers with the pause it already has.
So that nobody forgets one, a paused queue is in
[the list of the queues](#list-the-queues) also when it has no tasks, and the metric
[`codeq_queue_paused`](docs/observability.md#queues) is 1 for it.

A purge answers `{"purged":n,"remaining":true|false}`; repeat it while
`remaining` is true. It deletes the tasks for good, with their results, and
frees their deduplication keys. A task a worker holds is never purged. A purge
also takes tasks that are created while it runs, and workers go on claiming
unless the queue is paused.

In a Raft cluster the three routes turn on by themselves at
[cluster version](docs/upgrading.md#the-cluster-version) 2, when no node runs a
release before v0.7.0 any more; until then they answer `503`
`feature_unavailable`. While one node leads every shard, nothing is handed out once
the pause is answered. When
[several nodes lead](docs/cluster-operations.md#one-leader-for-every-shard), each stops
as soon as the pause has reached it, normally within a tenth of a second. See
[ADR 0020](docs/adr/0020-enforced-queue-policy.md).

### Dead-letter administration

Every task that fails is dead-lettered (`FAILED`), whatever failed it: its last
delivery was nacked or its lease ran out, its worker submitted a result with
the status `FAILED`, or it was nacked with `"retryable": false`. `error` says
why, also in the answer of `GET /v1/codeq/tasks/<id>/result`, and `state=dlq`
lists them all. An admin, or a token with `codeq:dlq:manage`, can put such a task
back on its ready queue as a fresh run (no attempts, no deferrals, no error, no
result), drain the whole dead-letter queue of a command, or delete a task no
worker holds. The tenant comes from the token; a task of another tenant answers
`404`.
A dead letter is kept for 14 days, or for the `dlqRetentionSeconds` of its
[topic](#queue-topic-administration).

```bash
# Requeue one task: 200 with the task, 409 task_not_in_dlq if it is not dead-lettered.
curl -X POST http://localhost:8080/v1/codeq/admin/tasks/<id>/requeue \
  -H 'Authorization: Bearer <admin-token>'

# Requeue up to `limit` tasks (default 100, max 1000) of a command's dead-letter queue.
curl -X POST 'http://localhost:8080/v1/codeq/admin/queues/GENERATE_MASTER/dlq/requeue?limit=500' \
  -H 'Authorization: Bearer <admin-token>'

# Delete a task: 204, or 409 task_in_progress while a worker holds it.
curl -X DELETE http://localhost:8080/v1/codeq/admin/tasks/<id> \
  -H 'Authorization: Bearer <admin-token>'
```

The bulk call answers `{"requeued":n,"remaining":true|false}`; repeat it while
`remaining` is true. A delete removes the task, its result and its queue entry;
see [ADR 0009](docs/adr/0009-dlq-operations.md) for what it leaves to the
retention sweep.

#### Dead-letter topics

When the topic of a queue has a `deadLetterTopicRef` and the tenant has a topic
with that name, each task that is dead-lettered also becomes a new task in the
queue of that topic. The original stays where it is and can still be requeued;
if it fails again, that makes another copy. The copy has the same payload and
metadata and belongs to the same trace. It has the lowest priority its topic
allows, the `maxAttempts` of its topic, no webhook, no `concurrencyKey`, and a note
of where it comes from, which its worker gets with the claim (`dead_letter` on the
worker stream):

```json
"deadLetter": {"sourceCommand": "payments-events", "taskId": "4f0c…",
               "attempts": 5, "error": "MAX_ATTEMPTS",
               "failedAt": "2026-12-25T10:00:21.4Z"}
```

A copy that is dead-lettered can be copied in turn. `path` then lists the queues
the payload was in before `sourceCommand`.

Make sure that something consumes the queue. Topics can be created in any order:
a reference to a topic that does not exist has no effect until it does. `PUT`
refuses one that leads back to the topic itself, and a payload never returns to
a queue it was in. `codeq_dead_letter_routes_total{command,outcome}` counts the
dead letters that were `copied`, and the ones that are in their own queue only
because of `no_topic`, `circle` or `absolute_expiry` (that topic takes tasks
with a deadline only). The log warns of such a topic at most once an hour.

### Recurring schedules

An admin, or a token with `codeq:schedules:manage`, can keep a cron rule next to
the queue; codeQ enqueues exactly one task per slot, even across restarts and
Raft leader changes:

```bash
curl -X PUT http://localhost:8080/v1/codeq/admin/schedules/nightly-sync \
  -H 'Authorization: Bearer <admin-token>' \
  -H 'Content-Type: application/json' \
  -d '{"cron":"0 3 * * *","timezone":"America/Sao_Paulo","command":"SYNC","payload":{"full":true}}'
```

`cron` takes the five standard fields or a descriptor (`@hourly`,
`@every 30s`); `timezone` is an IANA name (UTC by default). `priority`, 0 by
default, has to be one that the topic of the command allows. The response
shows `nextRunAt`, `lastRunAt`, `lastTaskId` and, in `recentRuns`, what became
of the last ten slots. `PUT` is idempotent,
`GET /v1/codeq/admin/schedules[/{name}]` reads, `DELETE` removes, and
`POST /v1/codeq/admin/schedules/{name}/run` creates one task now.

Three optional fields say how slots fire:

- `"jitterSeconds": 60` delays each task by a random time up to a minute, so
  that many schedules of one slot do not run in the same second.
- `"catchUp": {"policy": "none"}` says which slots still fire after nobody led
  for a while: `none`, `one` (the first missed one, the default) or `all`, up to
  `max`.
- `"overlap": "skip"` skips a slot while the task of the slot before it is
  unfinished.

[docs/schedules.md](docs/schedules.md) has every field and route. In Raft mode
schedules turn on by themselves at
[cluster version](docs/upgrading.md#the-cluster-version) 1, and what v0.7.0 added
to them at version 2, when no node runs a release before v0.7.0 any more. See
[ADR 0006](docs/adr/0006-recurring-schedules.md).

### Audit trail

Every request under `/v1/codeq/admin` that changes something, or that a rule of
codeQ refuses, leaves a record: who did what to what, when, and what came of it.
So does a task that an administrator cancels. An admin, or a token with
`codeq:queues:read`, reads the records of its tenant, the newest first:

```bash
curl 'http://localhost:8080/v1/codeq/admin/audit?action=queue.pause&target=GENERATE_MASTER' \
  -H 'Authorization: Bearer <admin-token>'
```

The records are replicated like the tasks and never hold a payload, a token or a
webhook. They are kept for 90 days unless `audit.retentionSeconds` says
otherwise. [docs/audit.md](docs/audit.md) has the actions, the filters and what
leaves no record.

### Web console

With `console.enabled: true` the server has a page for the browser at `/console/`. It
shows the queues and what holds them up, their tasks with payload, error and attempts,
the dead letters, the callbacks that have not arrived, the schedules, the topics with
their subscriptions, the audit trail and the members of a cluster. It can do what most of
the administrative routes above do, with the token that you sign in with. It is off by
default and loads nothing from another server. [docs/console.md](docs/console.md)
describes the views, the scopes they need and how the page is kept safe.

For high-throughput producers and workers, use the gRPC streaming API — a
long-lived bidirectional stream amortizes auth and pipelines acks. The
[Go SDK](#go-sdk) has a client for each side, and [docs/streams.md](docs/streams.md)
is for clients in other languages.

## Configuration

The server reads the YAML file that `CODEQ_CONFIG_PATH` names, if it is set,
then environment variables, which win over the file. Most settings have a
default; what a server needs to be told is how its producers and workers are
authenticated. [`deploy/config/codeq.example.yml`](deploy/config/codeq.example.yml)
is a complete file, and [the guide next to it](deploy/config/README.md) has the
rules.

- Nothing in a configuration is ignored silently. A key the server does not know, a
  value of the wrong type, a variable that is not the number or the boolean it
  should be, and a `CODEQ_CONFIG_PATH` that names no readable file stop the
  start. The errors are reported together, each with its key and line or its
  variable.
- `env` (`CODEQ_ENV`) is `dev`, the default, or `prod`, which refuses to start
  without the settings of a real installation.
- `logLevel` (`LOG_LEVEL`: `debug`, `info`, `warn` or `error`) and `logFormat`
  (`LOG_FORMAT`: `json` or `text`) decide what the server logs and how.
  `accessLog: true` (`ACCESS_LOG`) adds [a line for every HTTP
  request](docs/observability.md#access-log).
- `tls` gives the listeners their [certificates](docs/security/transport.md). A
  new certificate on disk is used without a restart.

`--validate` checks a configuration without starting the server. Run it with
the environment the server will have:

```bash
CODEQ_CONFIG_PATH=./codeq.yml codeq-server --validate

# The same with the image, before you upgrade to it:
docker run --rm -v "$PWD/codeq.yml:/codeq.yml:ro" -e CODEQ_CONFIG_PATH=/codeq.yml \
  ghcr.io/osvaldoandrade/codeq-service:0.7.0 --validate
```

It prints the effective configuration, with its secrets masked, and exits with
status 0; or it prints every error and exits with status 1. A deprecated setting
gives a warning and does not change the status. It opens no store and no port.

## Go SDK

The module has a client for each side of a queue:

| Package | What it is for |
|---|---|
| `pkg/producerclient` | creates tasks, waits for their results and cancels them, and publishes messages to topics |
| `pkg/workerclient` | claims tasks and runs your function for each of them |
| `pkg/adminclient` | administers a server: topics and their subscriptions, schedules, queues, dead letters, callbacks, the audit trail, the members of a cluster and backups |

```bash
go get github.com/osvaldoandrade/codeq/pkg/producerclient \
  github.com/osvaldoandrade/codeq/pkg/workerclient \
  github.com/osvaldoandrade/codeq/pkg/adminclient
```

Most of the code below comes from three small programs in [examples](examples/README.md),
which you can run as they are.

### Create tasks

```go
client, err := producerclient.New(producerclient.Config{
	HTTPBaseURL: os.Getenv("CODEQ_URL"), // https://codeq.example.com
	Token:       os.Getenv("CODEQ_PRODUCER_TOKEN"),
})
if err != nil {
	return err
}
defer func() { _ = client.Close() }()

// The deadline is how long the client goes on trying while the server does not
// answer.
ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
defer cancel()

// The number of the order is the ID of the task, so a second run of this
// program does not send the invoice again.
id, err := client.Produce(ctx, producerclient.CreateRequest{
	Command: "send-invoice",
	Payload: []byte(`{"order":1042,"to":"ada@example.com"}`),
	TaskID:  "invoice-1042",
})
```

While the server does not answer, `Produce` sends the create again until its context
ends. That makes no second task: the client gives an ID to a create that has no ID and
no key, and the server has one task for an ID. A create that has only a
`DeduplicationKey` is the exception. When a worker has claimed the first task in the
meantime, the same create makes another one.

`WaitResult` waits until the task has ended. A task that has failed or was canceled has
ended as well, and gives an error next to the record:

```go
result, err := client.WaitResult(ctx, id)
if errors.Is(err, producerclient.ErrNotCompleted) {
	return fmt.Errorf("the invoice was not sent: %s: %s", result.Status, result.Error)
}
```

### Publish messages

`Publish` gives a message to every [subscription](docs/subscriptions.md) of a topic whose
filter accepts it. Each of them gets a task of its own:

```go
// The number of the order is the ID of the message, so a second run of this
// program creates no task twice.
message, err := client.Publish(ctx, producerclient.PublishRequest{
	Topic:     "orders",
	MessageID: "order-1042",
	Payload:   []byte(`{"order":1042,"total":12}`),
	Metadata:  map[string]string{"region": "eu"},
})
```

The client sends the message again until every subscription has its task or the context
ends. `message.Tasks` is the number of these tasks. When no subscription accepts the
message it is 0, which is no error. The workers of the subscription `billing` claim the
command `orders:billing`, and find the ID of the message and the name of the subscription
in `Task.MessageID` and `Task.Subscription`.

### Run tasks

```go
client, err := workerclient.New(workerclient.Config{
	HTTPBaseURL: os.Getenv("CODEQ_URL"), // https://codeq.example.com
	Token:       os.Getenv("CODEQ_WORKER_TOKEN"),
	Commands:    []string{"send-invoice"},
	Concurrency: 4,
})
if err != nil {
	return err
}
defer func() { _ = client.Close() }()

// The first signal stops the worker, and Run returns once the invoices in hand
// are sent.
ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
defer stop()
return client.Run(ctx, handle)
```

`Run` calls your handler for each task:

```go
func handle(ctx context.Context, t workerclient.Task) workerclient.Result {
	var in invoice
	if err := json.Unmarshal(t.Payload, &in); err != nil {
		return workerclient.Failed("the payload is no invoice: " + err.Error())
	}
	id, err := send(ctx, in)
	switch {
	case err == nil:
		return workerclient.Completed(sent{MessageID: id})
	case errors.Is(context.Cause(ctx), workerclient.ErrCancelRequested):
		return workerclient.Cancelled()
	case errors.Is(err, errNoSuchAddress):
		return workerclient.Failed(err.Error()) // no retry helps
	default:
		return workerclient.NackWithBackoff(err.Error())
	}
}
```

| The handler returns | The task |
|---|---|
| `Completed(result)` | is done. The result is a JSON object, or `nil` |
| `NackWithBackoff(reason)`, `Nack(seconds, reason)` | is tried again later. After its last attempt it goes to the dead letters |
| `Failed(reason)`, `FailedWith(reason, result)` | goes to the dead letters at once |
| `Defer(seconds, reason)` | goes back to the queue, and the delivery does not count |
| `Cancelled()` | is canceled, because somebody [has asked for it](#cancel-a-task). The context of the handler ends then |

- **A handler can take as long as it needs.** The client renews the lease of the task
  until the handler returns. One that hangs keeps its task, so give the work in it a
  time limit. When a worker is gone, another one gets its tasks after `LeaseSeconds`,
  or after the default of the server, 300 seconds.
- **An outage does not end `Run`.** The handlers go on, and the client reports their
  results when the server is back. If that takes longer than the lease, the task runs
  again, so a handler has to bear a task that was begun before.
- **When its context ends,** `Run` takes no more tasks and waits for the handlers, for 25
  seconds at most (`DrainTimeout`). Tasks that are not done by then go back to the queue.
- **The token** needs the scopes `codeq:claim`, `codeq:heartbeat`, `codeq:nack` and
  `codeq:result`.

### Administer a server

```go
topic, err := client.PutTopic(ctx, queue, adminclient.TopicPolicy{
	PriorityTiers: []int{0, 5},
	MaxAttempts:   8,
	Retry:         &adminclient.RetryPolicy{Policy: "exp_full_jitter", BaseSeconds: 5, MaxSeconds: 900},
	MaxConsumers:  20,
})
```

There is a method for every administrative route of the [HTTP API](docs/api.md). A list
comes one page at a time, or as a loop over all pages:

```go
for task, err := range client.Tasks(ctx, queue, adminclient.TaskQuery{State: domain.QueueStateDLQ}) {
	if err != nil {
		return err
	}
	if !strings.Contains(task.Error, text) {
		continue
	}
	if _, err := client.RequeueTask(ctx, task.ID); err != nil {
		return fmt.Errorf("requeue %s: %w", task.ID, err)
	}
	fmt.Println("requeued", task.ID)
}
```

[Scopes](docs/security/scopes.md) says what the token of an administrator needs.

### Addresses, encryption and errors

- `HTTPBaseURL` works with every server. A producer or a worker with many tasks sets
  `Addr` instead, the address of a [gRPC stream](docs/streams.md), usually on port 9092
  for producers and 9091 for workers. It costs the server less than a request for each
  task. A stream cannot read tasks, so a producer that waits for results sets both.
- In a cluster give the client the addresses of all nodes, separated by commas. It goes
  on to another node when one stops or does not answer, and to the leader when a node
  names it.
- An `https` URL is encrypted. For a stream set `TLS`, to `&tls.Config{}` when the system
  trusts the CA of the server. `Insecure: true` says that plaintext is meant, to a server
  on the same machine for example. Without any of these the client logs a warning
  ([transport security](docs/security/transport.md#clients)).
- Errors have the codes of the server. Compare them with the values of `pkg/domain`, as
  in `errors.Is(err, domain.ErrQueueFull)` ([errors](docs/errors.md#go)).
- Upgrade the servers first, and then the programs that use the clients.

Callers outside Go talk to the HTTP API on `:8080`: the [quick start](#quick-start) shows
its requests, and [its OpenAPI document](docs/api.md) describes every route and can be
turned into a client.

### A server with your own authentication

`pkg/server` runs the server itself: `cmd/server` is one call to
`server.Main`. A program that needs its own authentication provider compiled
in registers it with `auth.RegisterProvider` and calls `server.Main` from its
own `main`; see [examples/custom-auth](examples/custom-auth).

## Comparison

| Property                            | codeq                          | Asynq             | BullMQ            | Celery            | Kafka                    |
|-------------------------------------|--------------------------------|-------------------|-------------------|-------------------|--------------------------|
| Storage                             | Pebble (LSM), embedded         | Redis             | Redis             | Redis/Rabbit      | Replicated log           |
| External dependency                 | **None**                       | Redis             | Redis             | Broker + RB       | KRaft / ZooKeeper        |
| Task semantics (claim/lease/DLQ)    | Yes                            | Yes               | Yes               | Yes               | No (log only)            |
| HA model                            | Raft consensus (f=1 with N=3)  | Redis repl        | Redis repl        | Broker-dep        | ISR + leader election    |
| Client surface                      | Go (HTTP + gRPC, Go SDK)       | Go only           | Node only         | Python only       | Polyglot                 |
| Single-node throughput (full cycle) | 76,639 tasks/s (gRPC)          | not measured here | not measured here | not measured here | n/a (no task semantics)  |

Only the codeq number is from an in-tree benchmark
(`internal/bench/profile_full_cycle_test.go`). It was measured with
`fsyncOnCommit: false`, the default of a single node, on a Linux box with twelve
cores, and it leaves the completion out
([why](#deployment-modes-and-measured-throughput)). The other rows describe storage
and topology, not throughput — measure each candidate on your own workload.

## Repo layout

```text
api/openapi/          the HTTP API as an OpenAPI 3.1 document
api/proto/            the protocols of the gRPC streams
cmd/                  thin entrypoints (codeq CLI, server)
internal/             unexported packages
  bench/              throughput + latency benchmarks (source of truth for perf claims)
  bootstrap/server/   application wiring (single, sharded, raft)
  buildinfo/          version, commit and build time of the running binary
  certs/              loads the certificates of the listeners and follows their files
  cli/                codeq CLI commands, profile config, installer
  core/               domain rules with no storage or transport imports
  application/        use-cases (schedules, topics, callbacks, the audit trail, the members of a cluster, raising the cluster version)
  leaderforward/      sends a request to the leader, and says who is asking
  peerversion/        asks the peers of a node for GET /version
  raft/               replicated log, FSM, mux transport (:7000)
  readiness/          readiness checks and the draining flag behind /readyz
  repository/         storage contracts consumed by the services
  server/
    http/             HTTP handlers by resource (tasks, topics, schedules, callbacks, audit, cluster, raftstatus, health) and the web console
    grpc/             producer (:9092) and worker (:9091) stream servers
    middleware/       auth, tracing, rate-limit, tenant extraction
  observability/      Prometheus collectors and OpenTelemetry setup
  services/           scheduler, results, callbacks
  storage/adapter/pebble/  Pebble persistence: tasks, results, callbacks, topics, schedules, audit records
  storage/datadir/    the marker of a data directory, checked at every start
pkg/                  public packages
  adminclient/        Go client for administrators
  api/                gRPC stubs for the producer and worker stream protocols
  auth/               JWT + tenant scoping
  config/             config parsing and validation
  domain/             task model
  producerclient/     Go client for producers
  server/             public entry point that runs a server (cmd/server calls it)
  workerclient/       Go client for workers
deploy/               docker-compose stacks and example configurations
examples/             example applications and integration patterns
helm/codeq/           Helm chart: a single node or a Raft cluster
npm/                  npm distribution wrapper for the codeq CLI
```

For high availability, use Raft replication: the
[Compose files of a cluster](deploy/docker-compose/raft-cluster/README.md) start three
nodes and show what happens when the leader dies, and the
[Helm chart](helm/codeq/README.md) runs a cluster on Kubernetes.
[Operating a cluster](docs/cluster-operations.md) says how to add, remove and replace
nodes while it runs, how to stop one without a break for the clients, how to move the
leadership, and how to go on when most of the nodes are lost for good.

## Install the CLI

On macOS, Linux, or Windows via Git Bash:

```bash
curl -fsSL https://raw.githubusercontent.com/osvaldoandrade/codeq/main/install.sh | sh
```

The script downloads the binary for your platform from GitHub Releases, checks
it against the checksums of the release and refuses it when they do not match.
When there is no binary for your platform it builds from source. You can also
install via npm, a thin wrapper that fetches and checks the same binary:

```bash
npm install -g --allow-scripts=@osvaldoandrade/codeq @osvaldoandrade/codeq
codeq version
```

The package on npm can be older than the latest release; `codeq version` says
which one you have.

A release also has the server as a binary, `codeq-server-<os>-<arch>`, for Linux
and macOS. The files and the image are signed;
[Verifying a release](docs/security/verifying-a-release.md) says how to check
them.

To generate a Docker or Kubernetes install bundle, run `codeq install`. It
defaults to the prebuilt `ghcr.io/osvaldoandrade/codeq-service` image — no
local build step — and accepts `--target docker|kubernetes`, `--size
dev|small|medium|large`, and `--execute` to launch immediately.
[The command line](docs/cli.md) has the other commands with their flags, and says how
to use them in a script and how to turn on the completion of the shell.

On Kubernetes it installs the [Helm chart](helm/codeq/README.md), which every
release from v0.8.0 on publishes as `oci://ghcr.io/osvaldoandrade/charts/codeq`.
`dev` and `small` are a single node, `medium` is a Raft cluster of three nodes and
`large` one of five.

## Documentation

The documents in [`docs/`](docs) change together with the code. The
[**codeQ wiki**](https://github.com/osvaldoandrade/codeq/wiki) explains more of the
ideas behind it, but it was last changed in May 2026 and describes the server of that
time. Where the two disagree, this repository is right, and
[docs/wiki-review.md](docs/wiki-review.md) lists what is wrong on each page. The wiki
has 43 pages across six sections:

- [Get Started](https://github.com/osvaldoandrade/codeq/wiki/Get-Started-Overview) —
  install, run locally, run in Docker, Docker Compose, Kubernetes.
- [Concepts and Architecture](https://github.com/osvaldoandrade/codeq/wiki/Concepts-Overview) —
  tasks, queue model, sharding, leases, multi-tenancy, persistence engine,
  consensus, failover, deployment modes.
- [Sous Functions](https://github.com/osvaldoandrade/codeq/wiki/Sous-Functions-Overview) —
  the FaaS layer ([github.com/osvaldoandrade/sous](https://github.com/osvaldoandrade/sous))
  built on top of codeQ.
- [CodeQ IO](https://github.com/osvaldoandrade/codeq/wiki/IO-Overview) —
  gRPC producer/worker streams, REST API, persistence engine, group commit,
  Raft replication, mux transport.
- [Observability](https://github.com/osvaldoandrade/codeq/wiki/Observability-Overview) —
  distributed tracing (OpenTelemetry), Prometheus metrics, pprof profiling,
  structured logging.
- [Performance](https://github.com/osvaldoandrade/codeq/wiki/Performance-Overview) —
  measured throughput, the cost of HA, multi-shard scaling, tuning knobs, bench
  harness.

The reference of the HTTP API is an OpenAPI 3.1 document that the tests hold the
server to: [docs/api.md](docs/api.md) says where to get it and how to read it. The
gRPC streams are in [docs/streams.md](docs/streams.md), and the commands of `codeq` in
[docs/cli.md](docs/cli.md).

The plan to 1.0 (features, their order and the exit criteria) is in
[docs/roadmap-1.0.md](docs/roadmap-1.0.md). Design decisions are recorded as
[ADRs](docs/adr/README.md). How the delivery promises are tested against
killed, paused and partitioned nodes is in
[docs/resilience.md](docs/resilience.md). What the metrics mean, what to alert on and
what the access log says is in [docs/observability.md](docs/observability.md), with
alert rules for Prometheus and a dashboard for Grafana in
[deploy/observability](deploy/observability).

What each release changed is in [CHANGELOG.md](CHANGELOG.md). What breaks in a
release, and what the release after it will change, is in
[UPGRADING.md](UPGRADING.md): read it before an upgrade. How to upgrade a
cluster without downtime, and until when you can go back, is in
[docs/upgrading.md](docs/upgrading.md). What stays as it is in every 1.x, and how
something goes away, is in [docs/compatibility.md](docs/compatibility.md). What a
worker does in place of the queue-ready subscriptions, which v0.9.0 removed, is in
[docs/worker-subscriptions.md](docs/worker-subscriptions.md).

The web console is in [docs/console.md](docs/console.md): how to turn it on, what it shows
and what it asks of the server.

What a token may do is in [docs/security/scopes.md](docs/security/scopes.md), and
how to encrypt the connections in
[docs/security/transport.md](docs/security/transport.md).

## Contributing

Issues and PRs are welcome. Before opening a PR, read
[CONTRIBUTING.md](CONTRIBUTING.md). Report a vulnerability in private, as
[SECURITY.md](SECURITY.md) describes.

## License

MIT. See [LICENSE](LICENSE).
