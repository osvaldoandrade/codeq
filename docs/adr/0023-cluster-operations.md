# ADR 0023: Cluster operations: membership, leadership transfer, drain, backup and durable defaults

- **Status**: Accepted
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: [roadmap to 1.0](../roadmap-1.0.md) items O2–O5

Code references are to `main` at `095589c`.

## Context

**Membership is fixed at bootstrap.** `raft.peers` is read once, when a
node with `bootstrap: true` finds no state, and every peer becomes a voter
(`internal/raft/db.go:298-319`). After that the configuration stored by
Raft is the truth and nothing in codeQ can change it: no code calls
`AddVoter`, `AddNonvoter`, `RemoveServer` or `LeadershipTransfer`. A voter
that lost its disk can return only under the same ID and address, with an
empty volume (`docs/storage-safety.md:109-111`). Growing a cluster,
shrinking it, or replacing a node with a new identity has no supported
path.

**Shutdown is abrupt for the cluster.** On SIGTERM the server stops HTTP
within 10 seconds and then runs the application shutdown within 5
(`cmd/server/main.go:89-102`), which stops the gRPC servers and closes
Raft and Pebble (`internal/bootstrap/server/application_pebble.go:932-947`).
A leader does not hand over first, so every rolling restart costs an
election timeout during which writes fail. Worker streams are cut without
notice, and nothing marks the node unready before its listener closes.

**There is no backup.** Nothing exports the state of a cluster, and no
document says how to recover one whose quorum is lost.

**Raft does not sync by default.** `fsyncOnCommit` is false unless set
(`application_pebble.go:77`). With it off, the Raft log, the stable store
that holds the term and the vote, and the state machine all write without
sync (`internal/raft/log_store.go:44`, `stable_store.go:27`, `fsm.go:34`).
A write acknowledged by a majority is then lost when a majority of the
processes is killed, or loses its power, at the same time. Without a sync
Pebble keeps the end of its log in the memory of the process until later
writes push it out, so on a quiet cluster the write can be minutes old
([#837](https://github.com/osvaldoandrade/codeq/issues/837); this paragraph
called the mode safe from a process crash before). Since v0.7.0 a sync in
the background bounds the loss to about the last `syncIntervalMs` (100), or
to ten times what a sync takes on a slower disk. A voter that loses its
recorded vote can vote twice in a term.
`README.md:97` describes the cost of Raft as a round trip "plus a majority
disk fsync".

## Decision

**Membership can be changed at runtime.** The routes need `codeq:operator`
(ADR 0018), are served by the leader, are idempotent, and act on every
shard group in turn.

| Route | Effect |
|---|---|
| `GET /v1/codeq/admin/cluster/members` | Per group: each member's ID, Raft and HTTP address, voter or non-voter, leader flag and applied index |
| `POST /v1/codeq/admin/cluster/members` `{id, raftAddr, httpAddr}` | Adds the node as a non-voter, waits until it has caught up, then promotes it to voter |
| `DELETE /v1/codeq/admin/cluster/members/{id}` | Removes the node. Refused when it would leave no quorum, unless `force=true` |
| `POST /v1/codeq/admin/cluster/transfer` `{to}` | Transfers leadership of every group, to `to` when given |

A node that is to join starts with `raft.join` naming existing members and
without `bootstrap`; it serves nothing until it is added. `raft.peers`
keeps its one use, the first bootstrap. The HTTP address of each member,
needed for leader forwarding, is in a replicated member record, so it
follows the membership. `raft.peerHTTPAddrs` stays, and comes first for the
nodes that it names. The CLI gains
`codeq cluster members|add|remove|transfer`. Replacing a dead node is a
remove followed by an add.

Amendment (2026-12-25): this ADR first said that the address *moves* into
the record. A new port, or the move to `https` (ADR 0022), is a change of
the settings, made on one node after the other. With the record first it has
no effect: every follower keeps the old address of the leader, until somebody
asks the leader itself to add each node again. So the setting wins. Adding a
node with an address that contradicts the setting of the leader is refused,
and every request to add a node brings the records of the others up to date
with the settings.

Amendment (2026-12-28): what was decided while this was built. The guide for
operators is [Operating a cluster](../cluster-operations.md).

- *A change can stop at any point.* The shard groups change one after the other,
  and a leader can go away in between. A node that votes in one group is a member
  of all of them and has caught up with each: it becomes a member of every group
  before it votes in the first, and loses its vote in every group before it leaves
  the first. So every state in between serves tasks, and the same request goes on
  from it. The leader of shard 0 decides. It writes the members into the log of a
  group as they are, has a quorum confirm that it still leads, and then changes the
  group on the condition that nothing has touched the members since. What a leader
  has decided that is not one any more is refused.
- *A node that waits to be added takes no part in Raft.* It may be a member that
  has lost its disk and does not know which writes it has confirmed. A vote of it
  could lose one of them. It gets the log once it is added, and votes once it has
  the state of every group.
- *An empty node finds out by itself that it has to wait.* Nobody thinks of
  `raft.join` when a disk is lost. So a node with an empty data directory asks the
  others before it takes part in anything. The version of a cluster rises above 0 only
  after every member has said that it holds something of the cluster. An empty node that
  meets a higher version has lost its data, or was never added. One such answer is
  enough. To form a cluster takes the answer of every other node, because one that is
  silent may have all of the data. The price is that the first start of a cluster needs
  every node once.
- *The directory of a node that asks or waits has data format 2.* v0.7.0 would let the
  node take part at once, and refuses a format that it does not know. The format is 1
  again when the node has the whole state, or knows that its cluster is new. A directory
  with tasks from a time without Raft keeps format 1, because an older release has to be
  able to go on with them.
- *`force` without a quorum takes effect when one node starts again.* An operator
  tells one node that is left which members are lost. The node checks that the
  quorum is gone and that they do not answer. When it starts, within an hour, it
  goes on with a configuration without them. The others that are left ask each
  other every few seconds and do the same.
- *Lost nodes that come back must not overwrite the cluster.* They can be a quorum
  of the group that they know, and Raft follows whoever has the higher term. So a
  cluster remembers whom it has gone on without. Every such loss raises the terms
  by 2^32, nodes refuse Raft requests from before it, and a lost node that hears of
  it stops.
- *The routes between the nodes are no part of the API.* The node that carries out
  a change calls the others below `/v1/codeq/admin/cluster/node`. Any release can
  change these routes, and the OpenAPI document leaves them out. A node refuses a
  request with a field that it does not know, or without one that it needs, before
  it does anything.

**One node leads every shard.** A claim finds only the tasks of the groups that its node
leads. When the groups have different leaders, a worker that asks one node misses
tasks, and a node that leads no group cannot answer. Every group elects on its own, so
this is common after a failure. Each node therefore hands the groups it leads to the
leader of group 0, three seconds after the last election, one after the other
([#882](https://github.com/osvaldoandrade/codeq/issues/882)). That was ten seconds until
v0.9.0. Nobody can publish to a topic meanwhile, because the tasks of a message go to
several groups (ADR 0025), and nothing got better by a longer wait.

- *The leader of a group decides alone.* It needs what Raft tells it and one
  `GET /readyz`. No node is preferred, nothing is stored, and a node of the previous
  release can be the target.
- *A transfer that does not arrive stops the writes of the group for up to an election
  timeout.* So the leader looks first: the other node votes, has the newest entry and
  is ready. Each failure doubles the wait before the next try, up to ten minutes.
- *`raft.keepLeadersTogether: false` turns it off*, for a cluster whose leaders are to
  share the work.

**Shutdown drains.** On SIGTERM, within `shutdown.gracePeriodSeconds`
(default 30):

1. readiness answers `503`;
2. a leader transfers leadership of its groups;
3. the node stops granting claims and sends a `Drain` event on its worker
   and producer streams, so clients finish what they are sending and
   reconnect elsewhere;
4. HTTP shuts down, background work stops, and Raft and Pebble close.

Tasks in progress keep their leases, which are stored. Pending callbacks
survive because they are stored too (ADR 0026).

Amendment (2026-12-28), from the work on it (#786). The guide for operators is
[Stop a node](../cluster-operations.md#stop-a-node).

- *The streams end before the leadership goes.* The steps above have it the other way
  round. What a worker reports on its stream is stored by a leader and passed on to
  nobody. With the leadership gone first, the results of the last tasks were refused
  and the tasks ran again. The background work ends before the leadership goes too:
  what a loop does as the leader and records afterwards, the next leader would do a
  second time. And the node waits for the administrative requests under way, for five
  seconds at most, because only the leader can write their records in the audit trail.
- *The workers leave first and the producers after them.* A create on a stream is passed
  on to nobody either. If the producers were sent away together with the workers, one
  long task on a stream would keep all of them from creating until it has ended: the node
  that stops takes no more creates then, and no other one leads yet.
- *HTTP goes on for five seconds after the signal.* Load balancers and the Services of
  Kubernetes need that long to notice that a node is not ready. The node passes on
  what they send it. This is no setting: a balancer that needs longer can probe more
  often. A node that nobody can replace skips it, so a single node ends as soon as its
  workers have finished.
- *One node gets all groups, and all at the same time.* It is the leader of group 0
  when that is another node, and otherwise the one that votes, has the newest entry
  and is ready. The groups stay together that way. When a transfer fails the node ends
  without it, and the others elect a leader.
- *A write waits instead of failing.* Raft refuses writes while a transfer runs, and
  has written nothing then. The node that hands over holds such a write until the term
  changes. The one that got it over HTTP holds it until it knows the next leader, for
  up to two seconds ([ADR 0003](0003-binding-scoped-tokens.md#leader-forwarding-platform-adr-0022-c15)). This
  also covers most elections after a node was lost. A node that has no address of
  another one passes nothing on, so it refuses the write at once.
- *The grace period is divided from its end.* The steps after the workers have the last
  15 seconds, or half of a period below 30 seconds, and each has a limit of its own. So
  a longer period gives the workers more time and nothing else.
- *The stores are synced before the first one closes.* A store waits for its compaction
  when it closes, and Pebble syncs the log only after that. A node that does not sync
  each commit lost its last writes when it ended meanwhile. It syncs the stores once
  more when it ends without having closed them. This is the one wait that a second signal
  does not end, because nobody would tell the producers that their tasks are gone. It
  ends two seconds after the period at the latest: the node has to stop when its disk
  does not answer too ([#941](https://github.com/osvaldoandrade/codeq/issues/941)).
- *A node that was removed from the cluster ends its streams with the same event.*
- *The Go clients leave and do not connect again.* The ones of v0.9.0 will
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).

**Backup is online; restore is offline.**

- `POST /v1/codeq/admin/cluster/backup` streams an archive: a manifest
  (format version, codeQ version, cluster ID, number of shards, applied
  index of each shard, time) and one stream per shard in the existing
  snapshot format (`internal/raft/snapshot.go:67-121`), taken from a Pebble
  snapshot after a Raft barrier so that it holds committed state only. The
  CLI wraps it as `codeq admin backup -o <file>`.
- Shards are captured one after another. Each is consistent in itself; the
  archive is not one instant across shards. A task lives in one shard and
  the catalogs live in shard 0, so no object is split.
- `codeq-server restore --from <file> --data-dir <dir>` writes the data
  directories of one node and refuses a directory that is not empty or a
  manifest it does not understand. The cluster is then bootstrapped from
  that node and the others are added through the membership routes.
- Tasks finished after the backup run again after a restore. Delivery is
  at least once, and the recovery guide says so.

Point-in-time recovery and incremental backups are out of scope.

Amendment (2026-12-25), from the work on it (#785):

- A shard is not one entry of the archive but several, of 4 MiB each. A tar
  archive states the length of an entry before its content, which nobody knows
  before the shard has been read. Put together, the parts are the stream.
- All shards are captured before the first byte is sent, so a slow client does
  not move them apart.
- A restored cluster is a new cluster with an ID of its own. The records of the
  cluster and of its members are left behind. A node of the old cluster that
  comes back is refused.
- Raft replicates its log and not the store. A node that began an empty log on a
  restored store would serve the tasks, and a member added to it would never get
  them. So the first start with Raft writes the restored state as a snapshot, and
  the log begins behind it, at a position that no older log has reached
  (`internal/raft/restored.go`). Until then the directory has a
  [data format](../upgrading.md#the-data-directory) that earlier releases refuse.

**Raft is durable by default.** With `raft.enabled`, `fsyncOnCommit`
defaults to true. A single node keeps the current default, and its loss
window is documented. An operator who accepts the risk sets
`fsyncOnCommit: false` explicitly. The README and the published
benchmarks are corrected to state which setting each number was measured
with.

## Consequences

- A cluster can grow, shrink and replace nodes without downtime, and a
  rolling restart no longer waits for an election.
- The Helm chart (roadmap item O6) can scale a StatefulSet by calling the
  membership routes.
- Operators have a recovery path that does not depend on a surviving
  quorum.
- **The durable default lowers throughput on existing Raft clusters at
  the upgrade.** It is announced one release ahead (ADR 0017), with the
  measured difference.
- The member record is a new replicated record and needs the cluster
  version gate of ADR 0024.
- Streams gain a `Drain` event; older clients ignore it and are
  disconnected as they are today.

## Alternatives considered

- **Edit `raft.peers` and restart every node**: this is what operators try
  today. The stored configuration wins, so it changes nothing.
- **Add a node directly as a voter**: an empty voter counts toward the
  quorum before it holds the log.
- **Forward a claim to the leaders of all groups**: every node could answer every
  claim, wherever the leaders are. But a claim that waits would wait on several nodes at
  once, and the limits of a queue would still count per leading node.
- **Remove unreachable members automatically**: a partition would shrink
  the cluster by itself. Removal stays an operator's decision.
- **Give the cluster a new ID when it goes on without lost members**: the stores of
  the nodes that are left have the old one, and a node with another ID cannot start.
  A list of the lost IDs alone does not do either: an ID can be added again, and
  then be lost again.
- **Order the recovery on every node that is left**: orders that name different
  nodes would split the cluster. One node decides, and the others follow it.
- **Copy the data directory as a backup**: without a barrier it can hold a
  torn view, and it couples the backup to the Pebble format.
- **Sync the log and vote but not the state machine**: they share one
  Pebble store and one write-ahead log per shard, so there is one setting.

## Open questions, settled

Settled on 2026-12-25, when the roadmap was started. They hold unless a later
ADR changes them.

1. Should adding a member wait for the promotion, or return at once with
   an operation to poll?

   *Answer*: It waits, with a timeout. The call is idempotent, so a caller
   that times out repeats it.

2. Should a backup be able to stream straight to object storage, or is a
   local file enough for 1.0?

   *Answer*: A stream to the caller, which the CLI writes to a file, is
   enough for 1.0.

3. Should the single-node default become durable too?

   *Answer*: No. A single node keeps its default, and the documentation says
   exactly what can be lost.

4. Should `force` removal exist at all in 1.0?

   *Answer*: Yes. Without it a cluster that has lost two nodes of three for
   good could not drop them.

## References

- ADR 0011 (each voter advertises its own peer address).
- ADR 0015 (a rollback that needs a manual check first).
- ADR 0018 (`codeq:operator`), ADR 0022 (TLS between peers), ADR 0024
  (cluster version), ADR 0026 (stored callbacks).
- `docs/storage-safety.md`.
