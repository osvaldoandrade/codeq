# Review of the wiki

The [wiki](https://github.com/osvaldoandrade/codeq/wiki) is a repository of its
own. No pull request reaches it and no test reads it. It was last changed on
22 May 2026 and describes the server of that time.

This list compares its 43 pages with v0.7.0. `L12` is line 12 of the source of a
page. Where a page and this repository disagree, this repository is right.

## How to use it

Clone the wiki with `git clone https://github.com/osvaldoandrade/codeq.wiki.git`.
Correct a page there, then tick it here and delete what the list says about it.

Before a minor release, read its section of the changelog and look for the pages
that describe what it changes. Correct them, or add an entry here.

A page that repeats a document of this repository is better replaced by a link to
that document. The pull request that changes the code can then change the text with
it. The list names the document where there is one.

## Mistakes on many pages

The first column is the word that the [list of the pages](#page-by-page) uses.

| Subject | What is true today |
| --- | --- |
| crash | With `fsyncOnCommit: false` a write is acknowledged before it is on the disk. A killed process loses what came after the last background sync, usually about 100 ms. In a cluster it takes a majority of the nodes at about the same time. `fsyncOnCommit: true` loses nothing that was acknowledged, with Raft too. [When an acknowledged write is on the disk](storage-safety.md#when-an-acknowledged-write-is-on-the-disk) names the default. |
| streams | The gRPC streams are off until `producerStreamAddr` and `workerStreamAddr` are set, which `codeq install`, the Compose files and the Helm chart do since v0.9.0. They are two services, usually on 9092 for producers and on 9091 for workers. A stream is not forwarded to the leader: a node that leads no shard ends it with `not_leader` and says where the leader is ([in a cluster](streams.md#in-a-cluster)). |
| lease | 300 seconds by default, not 60. The Go client renews the lease while a handler runs, also those of the tasks of a batch that wait for their turn, so a lease need not cover the work. |
| ending | A task is `PENDING`, `IN_PROGRESS`, `COMPLETED`, `FAILED` or `CANCELLED`. A result `FAILED` is not retried: the task goes to the dead letters at once. A nack, a defer, an abandon or the end of a lease brings a task back. |
| attempts | A claim counts an attempt, and nothing else does. After the end of a lease, or a nack with a delay, a task waits in `delayed` and not in `pending`. |
| owner | Over HTTP the worker is the name in the header `X-Worker-Id`, or the subject of the token without one, and a `workerId` in the body is ignored. Workers that share a token and send no name are one worker. A result that comes too late is refused with `not_lease_owner` or `task_not_in_progress`, and one that was accepted is final. See [operations of a lease holder](errors.md#operations-of-a-lease-holder). |
| redirect | No answer is a `307`. A follower forwards the request to the leader and answers `503 leader_unavailable` when it knows none. A `GET` is answered from the copy of the node, where a task created a moment ago may still be missing. |
| ring | The cluster without Raft is gone since v0.6.0, with its port 9090, `pkg/cluster` and the client that knows the shards. A server with `cluster`, `sharding` or `CLUSTER_GRPC_ADDR` in its configuration does not start. In a Raft cluster every node has a copy of every shard. |
| shards | One shard is the default. The number is fixed when the data directory is created: with another one the server does not start, and nothing converts the data. See [the data directory](upgrading.md#the-data-directory). |
| timers | `raft.heartbeatMS` is how long a follower waits for the leader before it starts an election, once to twice the value. `raft.electionMS` is how long a candidate waits for votes. `raft.leaderLeaseMS`, 500 by default, may not be above `raft.heartbeatMS`, so the values that the wiki recommends stop the start. |
| ports of Raft | `raft.bindAddr` has no default. With several shards, shard i listens on that port plus i, unless `raft.muxEnabled` is set. It is off by default. |
| idempotency | The key is `idempotencyKey` in the body. No header has it. It prevents a second task and not a second run, and results have no such key. The server [remembers a key](../README.md#repeat-a-create-safely) as long as it keeps the task. |
| metrics | `/metrics` is on the API port, 8080. The values of `status` are `COMPLETED`, `FAILED` and `CANCELLED`. No metric is per worker, per stream or per tenant, and there is no `codeq_dlq_depth` and no `codeq_subscriptions_active`. |
| logs | No line has a `traceparent`, a `service` or an `env`, and a create, a claim or a result leaves no line. What happened to a task is in `GET /v1/codeq/tasks/{id}`, with its `attemptLog`. |
| limits | A claim takes 10 tasks at most, so a `BatchSize` of 16 ends the Go client. A batch has 100 creates at most, and a body has 1 MiB. Priorities are 0 to 9, and a 10 is stored as 9. See [limits](limits.md). |
| figures | 76,639 tasks/s on one node and 9,000 to 10,000 cycles/s with Raft count creates and claims. The server refused the completions of these runs. The figures over HTTP contain the completion, so the two kinds cannot be compared. The [README](../README.md#deployment-modes-and-measured-throughput) says where they come from, and [performance](performance.md) has newer ones. |
| benchmarks | They need `-tags=bench`. Those with Raft are in `./internal/bootstrap/server`. They start their three nodes in one process and cannot be pointed at a server. See [how to repeat them](performance.md#how-to-repeat-it). |
| settings | An environment variable wins over the file. A key that the server does not know stops the start. The reference is [deploy/config](../deploy/config/README.md). |
| Sous | Sous is a project of its own that runs on codeQ, and not the Go SDK. The Go clients are `pkg/producerclient`, `pkg/workerclient` and `pkg/adminclient`. See [the SDK](../sdks/README.md). |
| webhooks | A URL with a loopback or private address is refused by default. See [outbound policy for callbacks](../deploy/config/README.md#outbound-policy-for-callbacks). |

### Code that has moved

33 pages name lines of code, 242 in all, and the code has moved since. Link to a
file without its lines, or to a document.

| In the wiki | Today |
| --- | --- |
| `pkg/app` | `internal/bootstrap/server` |
| `internal/repository/pebble` | `internal/storage/adapter/pebble` |
| `internal/controllers` | `internal/server/http` |
| `internal/middleware` | `internal/server/middleware` |
| `internal/producer`, `internal/worker` | `internal/server/grpc/producer`, `internal/server/grpc/worker` |
| `producerpb`, `workerpb` | `codeq.producer.v1`, `codeq.worker.v1`, in `api/proto` ([what is different](streams.md#from-the-names-before-v090)) |
| `internal/metrics`, `internal/tracing` | `internal/observability/metrics`, `internal/observability/tracing` |
| the start of the server in `cmd/server/main.go` | `pkg/server/server.go` |
| `pkg/persistence`, `internal/cluster`, `pkg/cluster` | gone |
| `docs/08b-…`, `docs/14-…`, `docs/41-…`, `docs/chapter/…` | gone |

## Subjects without a page

- A client of the gRPC streams in another language than Go: [streams.md](streams.md).
- Cancel a task: [README](../README.md#cancel-a-task).
- Topics, with their retries and retention: [README](../README.md#queue-topic-administration).
- Schedules: [schedules.md](schedules.md).
- Limits for a queue and tasks that share a key: [dispatch-limits.md](dispatch-limits.md).
- Pause, resume and purge a queue, and requeue its dead letters:
  [README](../README.md#pause-resume-and-purge-a-queue).
- Scopes, those of an administrator included: [security/scopes.md](security/scopes.md).
- Error codes, and what to send again: [errors.md](errors.md).
- Upgrade and rollback: [upgrading.md](upgrading.md).
- Checksums and signatures of a release:
  [security/verifying-a-release.md](security/verifying-a-release.md).

## Page by page

**Replace**: large parts of the page are wrong. Where a document follows, a link to it
can take the place of the page. **Correct**: single statements are wrong.

### Home and navigation

- [ ] [Home](https://github.com/osvaldoandrade/codeq/wiki/Home). Correct.
  - L40: there is no folder `wiki-staging/`, and nothing generates the wiki. It is
    edited in its own repository.
  - Sous (L13, L32), streams (L3), figures (L19).
- [ ] Sidebar. Add the [subjects without a page](#subjects-without-a-page).

### Get Started

- [ ] [Overview](https://github.com/osvaldoandrade/codeq/wiki/Get-Started-Overview).
  Replace: [quick start](../README.md#quick-start) and
  [install the CLI](../README.md#install-the-cli).
  - L9, L19: `install.sh`, npm and `go install` bring the CLI and no server. The
    server is the image, what `codeq install` starts, a build of the repository or,
    from v0.8.0 on, a binary of the release.
  - L13, L27: the chart is described in [its own README](../helm/codeq/README.md).
    It is not the Compose cluster.
  - L23: the Go clients speak HTTP or gRPC, and the messages of the two differ.
  - L55: `go.mod` asks for Go 1.26.
  - crash (L25), streams (L21), redirect (L35), ring (L21, L41), Sous (L11, L49),
    lease (L11).
- [ ] [Run Locally](https://github.com/osvaldoandrade/codeq/wiki/Get-Started-Run-Locally).
  Replace: [quick start](../README.md#quick-start).
  - L98 to L124: the steps fail. They create two tasks, claim the first and send
    the result of the second, which answers `409 task_not_in_progress`.
  - L23, L72: no installer brings the server.
  - L121: a result has the status `COMPLETED`, `FAILED` or `CANCELLED`. To give a
    task back there are the routes `nack`, `defer` and `abandon`.
  - L236: a claim for a command that the token does not name answers
    `403 event_type_not_allowed`, and an empty queue answers `204`.
  - L238: there is no Redis that the server could fail to reach.
  - L119, L151: the field is `leaseUntil`.
  - L133: the answer has the task and the result. What the worker sent is in
    `result.result`.
  - L147: a create answers `202` with the whole task.
  - L93: a producer may choose the ID itself, with `taskId`.
  - L80: there are no such log lines. Ask `GET /readyz`.
  - crash (L224: a volume does not help against a power failure), attempts (L119),
    settings (L37), Sous (L216), streams (L164 to L211).
- [ ] [Run In Docker](https://github.com/osvaldoandrade/codeq/wiki/Get-Started-Run-In-Docker).
  Correct.
  - L119, L122: artifacts go to `/tmp/codeq-artifacts` inside the container until
    `LOCAL_ARTIFACTS_DIR=/var/lib/codeq/artifacts` is set. The volume of the page
    stays empty.
  - L135: a release may raise the format of the data, and an older one then does
    not open it. See [rolling back](upgrading.md#rolling-back).
  - L9: `latest` is the last final release, not a build of `main`.
  - L64: `/metrics` is published with the API port.
  - L127: the caches follow the memory limit of the container.
  - crash (L117), ring (L17), settings (L99).
- [ ] [Run With Docker Compose](https://github.com/osvaldoandrade/codeq/wiki/Get-Started-Run-With-Docker-Compose).
  Replace: [guide of the template](../deploy/docker-compose/raft-cluster/README.md).
  - L59, L64, L105, L114: the leader is `.groups[0].leaderId` in the status. The
    page reads `.leaderID`, which is `null`, and L107 then stops a service `null`.
  - L186: do not run the template in production. Its token and its webhook secret
    are in the file.
  - L47: ask `GET /readyz` on each node. The log lines are other ones.
  - L3: the followers wait one to two seconds for the leader before they elect another.
  - crash (L86, L171, L173), redirect (L28, L78, L143), shards (L159 to L167).
- [ ] [Run In Kubernetes](https://github.com/osvaldoandrade/codeq/wiki/Get-Started-Run-In-Kubernetes).
  Replace: [README of the chart](../helm/codeq/README.md).
  - The page was written for an older chart. Its image tag, its token, its volume,
    its probes and its rollback do not fit the chart of today, and three replicas
    with the same `RAFT_*` variables cannot form a cluster.

### Concepts and Architecture

- [ ] [Overview](https://github.com/osvaldoandrade/codeq/wiki/Concepts-Overview).
  Correct.
  - L41: a claim that finds nothing answers `204`. With `waitSeconds` it waits up to
    30 seconds for a task.
  - ending (L13, L39), attempts (L31), owner (L19, L41), ring (L47), shards (L17).
- [ ] [Tasks and Results](https://github.com/osvaldoandrade/codeq/wiki/Concepts-Tasks-And-Results).
  Replace.
  - L109: `GET .../result` answers for every task that has ended, also when no worker
    sent a result, and with `404` until then. With `waitSeconds` the request waits for
    the end of the task.
  - L45, L49, L98: the server writes artifacts to files on the node that took the
    result, and a body has 1 MiB at most. For more, the worker uploads the file and
    sends its `url`. The `name` of an artifact in the body is a path that stays with
    its result, such as `logs/out.txt`.
  - L45, L99: `result` is optional.
  - L72: a finished task stays 24 hours and a failed one 14 days, unless its topic
    says something else.
  - L33: `error` is cleared when the task goes back to the queue. The `attemptLog`
    keeps it.
  - L21: a trace has spans for the create, the result and the webhook, and none for a
    claim or a heartbeat.
  - ending (L23, L53 to L68), attempts (L23, L31, L61), owner (L27, L96), webhooks
    (L19, L82).
- [ ] [Queue Model](https://github.com/osvaldoandrade/codeq/wiki/Concepts-Queue-Model).
  Replace.
  - L50, L52: nothing moves the delayed tasks on a timer. The next claim for the
    queue does, and until then they count as `delayed`.
  - L60: dead letters stay 14 days. They are listed with
    `GET /v1/codeq/admin/queues/{command}/tasks?state=dlq` and
    [requeued](../README.md#dead-letter-administration) by an administrator.
  - L62: a worker does say whether an error can be retried.
  - L89: finished tasks have an index since v0.7.0.
  - L97: a heartbeat writes the task.
  - crash (L66, L68), ending (L58, L83, L84), attempts (L42, L44, L82), owner (L68).
- [ ] [Sharding](https://github.com/osvaldoandrade/codeq/wiki/Concepts-Sharding).
  Replace.
  - L55, L71: the order by priority holds within a shard, not between shards. On a
    node of a cluster a claim sees only the shards that this node leads. See
    [shards and nodes](dispatch-limits.md#shards-and-nodes).
  - shards (L3, L73, L75, L141), ring (L5, L143), crash (L57, L67 to L69), limits
    (L57), figures (L79).
- [ ] [Leases and Ownership](https://github.com/osvaldoandrade/codeq/wiki/Concepts-Leases-And-Ownership).
  Replace.
  - L3, L128: the end of a lease refuses nothing by itself. Until the server has
    taken the task back, a late result is accepted.
  - L23, L39, L100: the server looks for ended leases every two seconds, and takes
    back up to 256 of them in each shard.
  - L73 to L82, L108: a heartbeat writes the task. It is not free.
  - owner (L84, L86, L112 to L120, L132), attempts (L67, L127), crash (L59, L129).
- [ ] [Multi-Tenancy](https://github.com/osvaldoandrade/codeq/wiki/Concepts-Multi-Tenancy).
  Replace.
  - L3, L7, L9: the claim is `tid`; `tenantId`, `tenant_id`, `organizationId` and
    `organization_id` work too. The value has to match `^[a-z][a-z0-9-]{1,62}$`,
    or every request answers `403`. There is no server without tokens.
  - L38, L59, L97: [rate limits](limits.md#rate-limits) are off by default and the
    same for every tenant.
  - L57: the leader handles creates and claims, so the limit is not multiplied by
    the number of nodes.
  - L63: every change of the configuration needs a restart.
  - L73: at 80 % of the disk new tasks are refused with `storage_capacity`, and
    claims and results go on. [Quotas](limits.md#quotas) bound a tenant.
  - L36: the statistics of all tenants need `allTenants=true` and the scope
    `codeq:operator`.
  - L26: a client may choose the ID of a task.
  - metrics (L77).
- [ ] [Authentication and Authorization](https://github.com/osvaldoandrade/codeq/wiki/Concepts-Authentication-And-Authorization).
  Replace: [scopes](security/scopes.md) and
  [deploy/config](../deploy/config/README.md).
  - L67, L91: `allowProducerAsWorker` was removed in v0.7.0, and the server does not
    start with it. See
    [one token that creates and works](security/scopes.md#one-token-that-creates-and-works).
  - L81: the settings are `producerAuthProvider`, `producerAuthConfig`,
    `workerAuthProvider` and `workerAuthConfig`. There is a third provider, `multi`.
  - L71: for the claims of a tenant see Multi-Tenancy above.
  - L73: without such a claim the subject is the tenant. Producers and workers with
    subjects of their own are then two tenants, and no worker sees a task.
  - L45: `exp` and `nbf` have no tolerance, and no setting gives them one.
  - L47: the keys of the issuer are refreshed in the background after five minutes.
    When that fails they are used for 15 minutes at most, and requests then answer
    `503 auth_unavailable`.
  - L63: `codeq:subscribe` is for webhooks. A claim that waits needs `codeq:claim`.
  - L17: `eventTypes` says what may be claimed. It limits creates only for the
    reserved commands that begin with `cf-`.
  - ring (L55).
- [ ] [Persistence Engine](https://github.com/osvaldoandrade/codeq/wiki/Concepts-Persistence-Engine).
  Replace: [storage and memory safety](storage-safety.md).
  - L71: `/health` answers `404`. Use `/livez` and `/readyz`.
  - L73: none of these metrics exists. The names begin with `codeq_pebble_` and
    `codeq_storage_`.
  - L13, L33, L57: the caches follow the memory limit of the container, and all
    shards share them. The settings are under `memory`.
  - L67: at its start, and when it becomes the leader, a node reads its waiting tasks
    again. A long backlog takes longer.
  - L83: results are under `codeq/results/`.
  - crash (L23, L49), metrics (L73), figures (L41, L45, L59, L87).
- [ ] [Consensus and Replication](https://github.com/osvaldoandrade/codeq/wiki/Concepts-Consensus-And-Replication).
  Correct.
  - L45: `fsyncOnCommit` is not ignored with Raft. The log is in the same store, and
    only this setting makes a write wait for the disk.
  - L3: after the death of a leader it takes one to three seconds, not milliseconds.
  - L45, L73: a node that restarts goes on from its own store and does not replay the
    log.
  - L77: every two to four minutes a node looks whether 8192 entries came since its
    last snapshot. Both have to hold.
  - redirect (L97, L115), ring (L103 to L111), timers (L49, L65), figures (L85, L115).
- [ ] [Cluster-Level Failover](https://github.com/osvaldoandrade/codeq/wiki/Concepts-Cluster-Level-Failover).
  Replace.
  - L103: the nodes call the addresses of `RAFT_PEER_HTTP_ADDRS`, not the clients.
    Each address has to reach that node. Behind a load balancer a forwarded request
    can meet a follower, which refuses it.
  - L67 to L71: a Go client has one connection. It goes to the leader when a node names
    it, tries its other addresses otherwise, and sends again what got no answer. See
    [in a cluster](streams.md#in-a-cluster).
  - L101: a node of three does not lead alone. It needs a second one.
  - L93: a new leader first applies what the old one committed and reads its waiting
    tasks. Claims and writes wait for that.
  - L77: the status needs a token. The probes `/readyz` and `/readyz/raft` do not.
  - A write that was on its way can end as `outcome_unknown`,
    `leader_forward_timeout` or `leader_forward_interrupted`. The page does not say
    [what to send again](errors.md#which-requests-to-send-again).
  - redirect (L5, L39 to L65, L79, L91, L105, L128), timers (L9, L27, L29, L95,
    L113), idempotency (L119, L121), figures (L71).
- [ ] [Deployment Modes](https://github.com/osvaldoandrade/codeq/wiki/Concepts-Deployment-Modes).
  Replace.
  - L15, L31: the server does not start with these two variables. It also needs the
    authentication of producers.
  - L51: when the shards of a cluster have different leaders, a claim on one node
    returns only tasks of the shards it leads. Workers have to ask every node.
  - L93: two Raft nodes are accepted.
  - L101: two adjacent minor releases work together. See
    [the contract](upgrading.md#the-contract).
  - crash (L13), shards (L17, L107), ring (L5, L83 to L93), redirect (L39, L41, L51,
    L67), idempotency (L39), ports of Raft (L49), streams (L9), metrics (L27, L103),
    figures (L11, L17, L37, L63 to L71, L116).
- [ ] [Architecture Overview](https://github.com/osvaldoandrade/codeq/wiki/Concepts-Architecture-Overview).
  Replace: [README](../README.md#architecture).
  - L163, L167: the settings are `producerStreamAddr`, `workerStreamAddr`,
    `tracingEnabled` and `tracingOtlpEndpoint`.
  - L109, L157: a subscription tells a worker that a queue has tasks, and its route
    is `/v1/codeq/workers/subscriptions`. The result of a task goes to the `webhook`
    of the task.
  - L169: there is no Pyroscope. `CODEQ_PPROF=1` opens the profiler on
    `127.0.0.1:6060`.
  - L89: a create answers `202`.
  - streams (L20, L77, L127, L147), redirect (L89, L103, L105, L185, L187), ring
    (L5, L34, L77 to L99, L115, L129, L165), metrics (L141), figures (L117, L163),
    settings (L99).

### Sous Functions

Six pages about [Sous](https://github.com/osvaldoandrade/sous). What they say about
Sous itself was not checked.

- [ ] [Overview](https://github.com/osvaldoandrade/codeq/wiki/Sous-Functions-Overview).
  Replace the parts about codeQ.
  - L39: no gRPC call reads a result. `GET /v1/codeq/tasks/{id}/result` does, and
    waits up to 60 seconds with `waitSeconds`.
  - L49: before 1.0 the streams can still change, which is announced one release
    ahead. See [ADR 0017](adr/0017-v1-contract.md).
  - streams (L25, L35, L37, L49), ending (L23), crash and lease (L47).
- [ ] [Concepts](https://github.com/osvaldoandrade/codeq/wiki/Sous-Functions-Concepts).
  Replace the parts about codeQ.
  - L21, L28, L68, L74, L76, L84: there is no `GetResult`, see above. The answer is
    `{"task": …, "result": {"status", "result", …}}`.
  - L80: the tenant is the one of the token that opened the stream. A create cannot
    name another one.
  - L20: a payload is JSON.
  - L36: there are seven results, also `NackWithBackoff`, `Defer` and `Cancelled`.
  - lease (L62, L82), idempotency (L9, L60), streams (L32, L52), webhooks (L24).
- [ ] [Get Started](https://github.com/osvaldoandrade/codeq/wiki/Sous-Functions-Get-Started).
  Replace the parts about codeQ.
  - L11: a codeQ with a configuration of its own does need a change, because its
    streams are off. It issues no tokens. It checks those of an issuer.
  - L35: there is no scope for producers. A worker needs a scope for each operation,
    its `eventTypes`, and the tenant of the producer. See [scopes](security/scopes.md).
  - L51, L53, L69, L71: the streams log one line when they start and none for a
    session or a task.
  - streams (L21 to L29, L33, L41, L61), lease (L65).
- [ ] [Configure Workers](https://github.com/osvaldoandrade/codeq/wiki/Sous-Functions-Configure-Workers).
  Replace.
  - L45: the order of `Commands` is a rank. A claim takes the first command that has a
    ready task, whatever the priorities in the others. With `*` alone in the token,
    `Commands` is required.
  - L77: a command that the token does not name is refused with the first claim, and
    ends the client.
  - L41: a lease over the limit of the server is refused, not cut.
  - L73: a worker with nothing to do sends nothing. The server holds its request until
    there is a task.
  - lease (L41, L51, L55, L57, L63 to L67), limits (L43), metrics (L71, L73), streams
    (L3, L21, L83).
- [ ] [Deploy](https://github.com/osvaldoandrade/codeq/wiki/Sous-Functions-Deploy).
  Replace the parts about codeQ.
  - L47, L49: a new function needs its name in the `eventTypes` of the token of the
    workers, unless they have `*`. Without it the claim of the worker is refused for
    all of its functions.
  - L15, L35, L49: the commands come with each claim. codeQ keeps no list of workers.
  - ending (L41, L43: a rollback that answers `Failed` sends the backlog to the dead
    letters), metrics (L15, L19).
- [ ] [Develop](https://github.com/osvaldoandrade/codeq/wiki/Sous-Functions-Develop).
  Correct.
  - L13: a task that ran twice and completed is no dead letter. `attempts` and
    `attemptLog` show it.
  - lease and ending (L25, L27), owner (L25, L35), crash (L19), metrics (L41).

### CodeQ IO

- [ ] [Overview](https://github.com/osvaldoandrade/codeq/wiki/IO-Overview). Correct.
  - L9, L17: only 8080 is open by default. Do not put the port of Raft behind a load
    balancer: it is for the peers.
  - L61: there is no `MaxInflightMsgs`. That is a setting of another Raft library.
  - L71: the multiplexer joins the Raft groups of the shards. The gRPC streams have
    ports of their own.
  - L68: a handler has seven results to choose from.
  - ending (L85), crash (L3, L11, L49, L79), ports of Raft (L13), redirect (L71),
    figures (L47).
- [ ] [Producer Stream](https://github.com/osvaldoandrade/codeq/wiki/IO-Producer-Stream).
  Correct.
  - L143: `MaxAttempts` counts deliveries. With 3 there are two retries.
  - L139: the claim of the token is `eventTypes`. It says what a worker may claim.
  - L5, L56: every create counts for the [rate limit](limits.md#rate-limits).
  - L25 to L32, L64 to L133, L151, L153: `Produce` and `ProduceBatch` are methods of the
    client since v0.9.0. It connects at the first call and again after an outage. `Connect`
    and `Session` are deprecated.
  - L155: the client sends a create again that got no answer, under the same ID.
  - L159: a refused create is a `*domain.Error`, and `domain.CodeOf` reads its code.
  - streams (L3, L22), limits (L97, L111, L131, L141), metrics (L161), webhooks
    (L142), figures (L58).
- [ ] [Worker Stream](https://github.com/osvaldoandrade/codeq/wiki/IO-Worker-Stream).
  Replace: [README](../README.md#go-sdk).
  - L42, L52: there are seven results. `Defer` is the one for a task that the handler
    did not try, and it uses up no attempt.
  - L50: `Abandon` is deprecated, and `Defer(0, "")` does the same. A worker that stops
    gives back by itself what its handlers have not done.
  - L9: the commands come with each claim and not with `Hello`.
  - L11: a claim waits until there is a task. Nothing polls.
  - L82 to L121: the example does not compile.
  - ending (L46), lease (L13, L58, L60), limits (L76), streams (L3, L25, L94), figures
    (L5, L139).
- [ ] [REST API](https://github.com/osvaldoandrade/codeq/wiki/IO-REST-API). Replace.
  - L58: a create answers `202` with the whole task.
  - L14, L60: a batch is an object, `{"tasks": […]}`, and answers `200` with one entry
    for each. Look at every entry. The batch of results is `{"results": […]}`, and a
    batch claim needs a `count`.
  - L116: the code is in `error`, as in `{"error":"task_not_found","message":"…"}`. See
    [errors](errors.md).
  - L38: the claim is `scope`, one string with spaces between the scopes.
  - L62: the key lives as long as its task.
  - L100: without a result the answer is `404`. It is not a task with the status
    `PENDING`.
  - L122: rate limits are per tenant, off by default, and count the streams too.
  - L9 to L30, L126: missing are cancel, defer and progress, topics, schedules, the
    tasks of a queue, pause, resume and purge, and the probes.
  - L25: a subscription is a webhook and needs a `callbackUrl`.
  - L32: each group of routes for administrators has [its scope](security/scopes.md).
  - owner (L75, L87), ending (L92), limits (L53), redirect (L118).
- [ ] [Persistence Engine](https://github.com/osvaldoandrade/codeq/wiki/IO-Persistence-Engine).
  Correct.
  - L41: the setting is `persistenceConfig.fsyncOnCommit`.
  - L39: no retry of the producer covers the loss. The lost tasks were acknowledged.
  - L13: see Persistence Engine under Concepts for the caches.
  - L62: the intervals of the reaper have no setting.
  - L68: there are no histograms per operation.
  - crash (L5, L39, L45, L48), metrics (L66), ring (L60), figures (L45, L48, L72).
- [ ] [Group-Commit Coalescer](https://github.com/osvaldoandrade/codeq/wiki/IO-Group-Commit-Coalescer).
  Correct.
  - L3: there is one coalescer for each shard.
  - L95: with Raft the log and the state go to the same store without it.
  - L107: the commits have no timer, but a sync follows them every 100 ms. The page
    does not say that a commit can be lost until then.
  - figures (L117, L133, L135).
- [ ] [Raft Replication](https://github.com/osvaldoandrade/codeq/wiki/IO-Raft-Replication).
  Correct.
  - L105: a read on a follower is not forwarded. To read what you have just written,
    ask the leader.
  - L95: the followers wait one to two seconds for the leader before they elect another.
  - L73, L83: for snapshots see Consensus and Replication above. One or two are kept,
    by the size of the volume.
  - L103: shards add no room, because every node has all of them.
  - crash (L17), ports of Raft (L89, L91), redirect (L13, L97, L105), figures (L27,
    L63).
- [ ] [Mux Transport](https://github.com/osvaldoandrade/codeq/wiki/IO-Mux-Transport).
  Correct.
  - The page never says that the multiplexer is off by default, and how to turn it on:
    `raft.muxEnabled`, on all nodes at once.
  - L118: `/metrics` has nothing of the transport.
  - ports of Raft (L92, L114), metrics (L110), streams (L110, L114), shards (L11, L13,
    L104), ring (L110, L122).

### Observability

- [ ] [Overview](https://github.com/osvaldoandrade/codeq/wiki/Observability-Overview).
  Replace.
  - L26 to L32: a slow webhook cannot raise
    `codeq_task_processing_latency_seconds`. It is measured from the create to the
    result, and the webhook comes later.
  - L22, L30: there are no spans for a claim and a heartbeat.
  - L20, L32: the profiler is off until the server starts with `CODEQ_PPROF=1`.
  - logs (L5, L30, L34, L38), metrics (L11, L20).
- [ ] [Tracing](https://github.com/osvaldoandrade/codeq/wiki/Observability-Tracing).
  Replace.
  - L43 to L64: the spans are `HTTP <method> <route>`, `codeq.task.create`,
    `codeq.task.submit_result`, `codeq.webhook.task_result` and
    `codeq.webhook.queue_ready`, and `codeq.task.handle` of the Go worker client.
  - L72, L76: `http://` in the endpoint does not turn TLS off. Set
    `tracingOtlpInsecure: true` for a collector without it. The exporter speaks OTLP
    over gRPC only.
  - L74, L90: a `tracingSampleRatio` of 0 becomes 1. To record nothing, leave tracing
    off.
  - L78: a collector that cannot be reached does not show at the start.
  - L86: spans do have the ID of the task, the path of the request and the host of the
    webhook.
  - logs (L94), ring (L41).
- [ ] [Metrics](https://github.com/osvaldoandrade/codeq/wiki/Observability-Metrics).
  Replace.
  - L40, L97 to L103, L124: the rule and the alert compare with `failed` and never
    fire.
  - L62, L127: there is no `codeq_queue_depth` since v0.9.0. Use
    `codeq_queue_tasks{state="ready"}`.
  - L46: a delivery counts once, after its last attempt.
  - L48: `operation` has values such as `create_task`, `claim` and `task_result`. There
    is no `tasks`.
  - L25: in a cluster the leader counts. Add up the nodes.
  - metrics (L32, L62), logs (L86, L131).
- [ ] [Profiling](https://github.com/osvaldoandrade/codeq/wiki/Observability-Profiling).
  Replace.
  - L21, L31, L44: the profiler listens on `127.0.0.1:6060`, so the command of L44
    works only on the machine itself. `CODEQ_PPROF_ADDR` changes the address.
  - L90 to L96: Raft replicates over TCP and not over HTTP. The contention of this
    finding was in the HTTP client of the load generator.
  - benchmarks (L69), figures (L86).
- [ ] [Logging](https://github.com/osvaldoandrade/codeq/wiki/Observability-Logging).
  Replace.
  - L43, L71: the level is fixed at the start.
  - L45: the Raft library writes plain text to stderr, whatever `logFormat` says.
  - L51: `debug` adds a few lines, and none for a commit or a claim.
  - L59, L133 to L143: alert on the field `event`, which has a stable name such as
    `codeq_storage_sync_failed`.
  - L64, L67, L122: the line about a failed callback has the host and no URL, command
    or tenant.
  - logs (L3, L14, L39, L75, L77, L122 to L131, L141, L167).

### Performance

- [ ] [Overview](https://github.com/osvaldoandrade/codeq/wiki/Performance-Overview).
  Replace: [performance](performance.md).
  - L23: the two figures are from different setups, a cluster over HTTP and a single
    node over gRPC.
  - L45: the test cannot run against three machines. For a server that runs there are
    the [k6 scenarios](../loadtest/README.md).
  - figures (L11, L13, L53, L57, L63), crash (L67), benchmarks (L9, L53).
- [ ] [Single-Node Throughput](https://github.com/osvaldoandrade/codeq/wiki/Performance-Single-Node-Throughput).
  Replace.
  - L3, L7: the server refused the completions of these runs, and the handler counted
    them all the same.
  - L15, L19: the REST figure is from a cluster of three nodes.
  - L29: a producer does not repeat a create that was acknowledged and then lost.
  - figures (L3, L19, L35, L67), crash (L25, L29), benchmarks (L65).
- [ ] [Cost of HA](https://github.com/osvaldoandrade/codeq/wiki/Performance-Cost-Of-HA).
  Replace: [a cluster with and without the syncs](performance.md#a-cluster-with-and-without-the-syncs).
  - L11: the factor of 7.5 divides two benchmarks with different load, 32 producers on
    one stream and 128 on twelve. It is not the price of Raft.
  - L23, L61 to L65: no write of these runs waited for the disk. The page has to say
    what that means for a crash.
  - L21, L43: the three nodes were in one process, with timers of 50 ms.
  - L57: in a cluster a stream needs the leader.
  - figures (L3, L7, L9, L11), redirect (L9), benchmarks (L3).
- [ ] [Multi-Shard Scaling](https://github.com/osvaldoandrade/codeq/wiki/Performance-Multi-Shard-Scaling).
  Replace.
  - The page recommends a number of shards and does not say that it cannot be changed
    later, nor that priorities hold only within a shard.
  - L13: there is no `/v1/codeq/stats`. Use `GET /v1/codeq/admin/queues`.
  - L21, L45: the caches follow the memory limit, and `memory.pebbleCacheBytes` sets
    them.
  - L61: the Compose files run one shard. With several, each node needs a worker of its
    own.
  - shards (L31, L43, L57 to L61), figures (L33, L49).
- [ ] [Tuning Knobs](https://github.com/osvaldoandrade/codeq/wiki/Performance-Tuning-Knobs).
  Replace.
  - L33 to L45: the keys in the file are `raft.heartbeatMS`, `raft.electionMS`,
    `raft.leaderLeaseMS`, `raft.commitMS` and `raft.applyTimeoutSeconds`.
  - L41: `raft.commitMS` batches nothing. It decides how soon followers hear of a
    commit when nothing else is written.
  - L27: `IdleBackoff` has no effect since v0.9.0. Before that it was the pause after a
    claim that failed. A worker with an empty queue does not poll.
  - timers (L35, L37, L39, L61), limits (L23, L61), lease (L23, L25), shards (L11,
    L61), crash (L13).
- [ ] [Bench Harness](https://github.com/osvaldoandrade/codeq/wiki/Performance-Bench-Harness).
  Replace: [how to repeat it](performance.md#how-to-repeat-it) and
  [the load tests](../loadtest/README.md).
  - L11, L31, L47, L92: none of the commands runs. This one does:
    `go test -tags=bench -v -run='^TestProfile_FullCycle$' -count=1 -timeout=180s ./internal/bench/`.
  - L129: see Overview for tests against machines.
  - L78: `TestRaftProfile_GRPC4Shard` and `TestRaftProfile_4Shard` write profiles.
  - L103: there is no switch for the coalescer.
  - L27: `PHASE6_BATCH=32` is over the limit of a server with the default settings.
  - figures (L18, L25, L27, L38 to L55), redirect (L47, L59).

## Links that lead nowhere

| Page | Links to pages that do not exist |
| --- | --- |
| Authentication and Authorization | `14-configuration` (L106) |
| IO: Overview | `Concepts-Replication` (L79) |
| Producer Stream | `Get-Started-Go-SDK` (L165) |
| Worker Stream | `Concepts-Workers`, `Performance-Tuning` (L137) |
| REST API | `Performance-Tuning` (L122), `Concepts-Wire-Format` (L126) |
| IO: Persistence Engine | `Concepts-Persistence-Architecture`, `Monitoring-Persistence` (L68), `Benchmarks-Single-Node`, `Concepts-Idempotency`, `Concepts-Leases`, `Concepts-Queues` (L72) |
| Group-Commit Coalescer | `Benchmarks-Single-Node` (L117, L143), `Benchmarks-Cluster`, `Concepts-Persistence-Architecture` (L143) |
| Raft Replication | `Operations-Cluster-Tuning` (L19), `Benchmarks-Cluster` (L63, L109), `Concepts-Cluster-Shards` (L103, L109) |
| Mux Transport | `Concepts-Cluster-Shards` (L110, L122), `Benchmarks-Cluster`, `Concepts-Cluster-Shards-Grpc` (L122) |
| Single-Node Throughput | `Pebble-Sharding`, `Pebble-Storage`, `SDKs-Overview`, `SDKs-Producer` (L73) |
| Cost of HA | `Architecture-Raft`, `Architecture-Replication` (L73) |
| Multi-Shard Scaling | `Pebble-Sharding` (L71) |
| Tuning Knobs | `Architecture-Raft` (L67) |
| Bench Harness | `Architecture-Overview`, `Architecture-Raft`, `Pebble-Storage` (L133) |
