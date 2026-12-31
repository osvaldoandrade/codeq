# Operating a cluster

How to start a new Raft cluster, look at the members of one that runs, stop, add,
remove and replace a node, move the leadership, and go on when most of the nodes are
lost for good.
The design is [ADR 0023](adr/0023-cluster-operations.md).

**The cluster takes no writes and some of its nodes will not come back?** Go to
[When the quorum is lost for good](#when-the-quorum-is-lost-for-good).

| What you want to do | How |
|---|---|
| [Start a new cluster](#start-a-new-cluster) | start all of its nodes |
| [See the members](#see-the-members) | `codeq cluster members` |
| [Stop a node](#stop-a-node), or start it again | `SIGTERM`: it hands its work over by itself |
| [Add a node](#add-a-node) | start it with `raft.join`, then `codeq cluster add <id> --raft-addr <host:port> --http-addr <url>` |
| [Remove a node](#remove-a-node) | `codeq cluster remove <id>` |
| [Replace a node](#replace-a-node) that is dead or has lost its disk | remove it, start it empty, add it |
| [Move the leadership](#move-the-leadership) | `codeq cluster transfer [id]` |
| [Have one node lead every shard](#one-leader-for-every-shard), or not | nothing, or `raft.keepLeadersTogether: false` |

## Start a new cluster

1. Give all nodes the same `raft.peers`, with the Raft address of each, and the same
   `raft.peerHTTPAddrs`, with their HTTP addresses. Exactly one gets
   `raft.bootstrap: true`.
2. Start all of them, in any order, with empty data directories.
3. Take `raft.bootstrap` away when the cluster runs. The node needs no restart for that.
   If all nodes ever start [with empty directories by
   mistake](storage-safety.md#a-node-that-starts-with-an-empty-data-directory), they then
   wait and do not form a new cluster without your tasks.

An empty node cannot know whether it is new or has [lost its
data](storage-safety.md#a-node-that-starts-with-an-empty-data-directory), so it asks the
others whether there was a cluster before. When all of them have answered and there was
none, the one with `raft.bootstrap` forms it. **The first start therefore needs every
node once.** Later a majority is enough.

Until then the nodes answer `503`. Their logs name the ones that have not answered, and
so does the check `membership` of `GET /readyz`:

```
this node holds nothing of a cluster and asks the others whether it was a member before; still without an answer: node-3
```

If a node cannot start at all, take it out of both settings on the others, restart them,
and [add it](#add-a-node) later.

In Kubernetes no node is ready before it has reached the others. In manifests of your own
set `podManagementPolicy: Parallel` in the StatefulSet and `publishNotReadyAddresses:
true` in its headless Service. The [Helm chart](../helm/codeq/README.md) has both.

### The ID of the cluster

A cluster that has just been formed serves tasks at once. Its ID comes a moment later:
the leader of the first shard writes the record of the cluster once every member has
answered it on `GET /version` and holds something of the cluster. `GET /version` then
shows `clusterId` and `"formed": true` on every node, and each logs `the cluster has
its record`. Until then the answer has no `formed`, which means false: that is so for
about a second after the nodes of a new cluster have started, and for as long as a
member does not answer. Until then a backup and a change of the members answer `503`
`feature_unavailable`, because both go by the ID.

While the record has to wait, the leader logs `the cluster cannot get its record yet`,
when the reason changes and every ten minutes, with one reason for each member:

| Reason | What to do |
|---|---|
| `… did not say who it is: raft.peerHTTPAddrs has no address for …` | Add the address on every node |
| `… did not say who it is: …` | The node is down or cannot be reached over HTTP from the leader. With an `https://` address the leader also has to trust its certificate ([the HTTP listeners of the nodes](security/transport.md#the-http-listeners-of-the-nodes)) |
| `… the address given for A, was answered by B` | The address leads to another node, such as a load balancer; give each node its own |
| `… belongs to another cluster, …` | That node runs on the volume of another cluster: attach the right one, or [replace the node](#replace-a-node) |
| `… holds nothing of the cluster yet` | The node has not received anything of the cluster. This passes within seconds. If it does not, the log of that node says why |

## Before the first command

- **You need a token with the scope `codeq:operator`**
  ([scopes](security/scopes.md#the-operator-of-an-installation)).
  `codeq:admin` does not include it. The commands use the token of your profile,
  or the one in `--producer-token`.
- **Any member takes a command.** `--base-url` says which one you talk to, and a
  follower passes the command on to the leader. Only a cluster that has lost its
  quorum has no leader; there you talk to one node in particular.
- **The cluster needs its ID.** Until it has [its record](#the-id-of-the-cluster) the
  commands answer `feature_unavailable`. Going on without a lost quorum works without it.
- **Every command can be repeated.** The leader can change in the middle of one,
  or a node can die. The cluster goes on serving in every state that this leaves,
  and the same command goes on from there. `codeq` repeats it by itself until
  `--timeout`.

## See the members

```
$ codeq cluster members
GROUP  MEMBER  ROLE    RAFT ADDRESS  HTTP ADDRESS        APPLIED  LAST CONTACT
0      node-1  leader  node-1:7000   http://node-1:8080  4711     0s
0      node-2  voter   node-2:7000   http://node-2:8080  4711     20ms
0      node-3  voter   node-3:7000   http://node-3:8080  4709     39ms
1      node-1  leader  node-1:7000   http://node-1:8080  4502     0s
...
```

Each shard is a Raft group of its own, so a member has one line per shard.

| Column | What it says |
|---|---|
| `ROLE` | `leader`, `voter`, or `non-voter` for a node that is being added or removed. `not finished` is a node that is in no group: a command about it was interrupted. Repeat it, or remove the node. |
| `APPLIED` | The last entry of the log that is in the store of the member. The differences show who is behind. |
| `LAST CONTACT` | How long ago the member has answered the leader. |

A text at the end of a line says why the member does not answer.

[Alerts](observability.md#what-to-alert-on) for Prometheus tell you when a shard has no
leader, and when a member is cut off or falls behind.

## Stop a node

Send it `SIGTERM`, as Kubernetes, Docker and systemd do. The node hands its work over
and ends:

1. It is not ready any more. `/readyz` and `/healthz` answer `503` with the status
   `draining`, and `/livez` goes on with `200`.
2. It tells the workers on its streams to leave. They get no new tasks, finish the ones
   that they have, and the node stores the results. A worker whose [leases last for long
   enough](#how-long-a-stop-takes) leaves at once instead, and reports to the next leader.
   The producers on its streams go on until the workers have left, because no other node
   takes their tasks yet, and leave then.
3. It hands out no tasks over HTTP either: a claim that waits gets an empty answer. It
   sends no other [callback](callbacks.md), and those on their way get three seconds to
   arrive. The next leader sends the ones that are left. A
   [backup](recovery.md#take-a-backup) that this node sends breaks off. For an
   administrative request it waits, for five seconds at most. Then another node takes
   over every shard that this one leads, which takes some milliseconds and no election.
4. It goes on answering HTTP until five seconds after the signal, and passes the
   requests on to the new leader. A load balancer or a Service of Kubernetes needs some
   seconds to notice that a node is not ready, and sends it requests until then.
5. It finishes the requests in flight and closes its stores.

Behind a load balancer clients notice nothing but a short wait. A client that knows
the addresses of the nodes goes to another one when this one refuses the connection.
Tasks in progress keep their leases, so a worker over HTTP sends its result to any
other node.

A single node has nobody who takes over, so it skips the five seconds and ends as soon
as its workers have finished. When nothing is going on, that is at once as a rule. Three
things can hold it up: a callback whose receiver does not answer, for three seconds, an
HTTP connection that was opened and has not sent a request yet, for about six seconds,
and a store that Pebble is compacting, until that is done.

A second signal skips every wait but the one for the disk, and the node ends within
about two seconds. The tasks of its workers may run again, and a callback that was on
its way may arrive twice.

Neither a second signal nor the end of the grace period loses a write that the node has
acknowledged. The node syncs all its stores before it closes the first one, and once more
when it ends without having closed them. That takes a moment, unless the disk is behind.
Then the node waits for it, also after a second signal, but not for longer than two
seconds after the grace period. If that is not enough, its error says that the last
writes can be lost. A third signal ends the node at once, as `kill -9` does, and can lose
them too.

### How long a stop takes

| Setting | Environment variable | Default | What it does |
|---|---|---|---|
| `shutdown.gracePeriodSeconds` | `SHUTDOWN_GRACE_PERIOD_SECONDS` | `30` | How long all of this takes at most, 1 to 3600 seconds. Two seconds more when the disk does not answer to the last sync |

The last 15 seconds belong to the steps after the workers, or the second half of a grace
period below 30 seconds. The time before that is for the workers on the streams:

- **Workers with the Go client do not need it, however long their tasks
  take,** if their `LeaseSeconds` are at least 60 and at least 30 more than the grace
  period. So the default of 300 fits a grace period of up to 270 seconds. They leave at
  once, their handlers go on, and the next leader gets the results. A single node gets
  them when it is back.
- **For all others, set the grace period to the time that the longest task on a stream
  takes, plus 15 seconds.** A worker that has not finished by then loses its stream, and
  its task runs again when the lease is over.

**Whatever sends the signal has to wait at least five seconds longer than that** before
it kills the node:

| The node runs in | Setting | If you do not set it |
|---|---|---|
| Kubernetes | `terminationGracePeriodSeconds` | 30 seconds. The [Helm chart](../helm/codeq/README.md) sets 60, and refuses a value that is too small |
| Docker | `stop_grace_period` in the compose file, or `docker stop -t` | 10 seconds. The compose files of codeQ set 40 |
| systemd | `TimeoutStopSec` | 90 seconds |

The log has a line for every step, with the `event` `codeq_drain`, the name of the
`step` and how long it took (`tookMs`). These warnings ask for something:

| `step` | The message begins with | What to do |
|---|---|---|
| `streams` | `the time was over before all workers had left` | The leases or the grace period are [too short](#how-long-a-stop-takes) for the tasks. `workersCut` says how many workers it was. |
| `streams` | `the time was over before all producers had left` | A producer that does not leave when it is told to goes on creating until its stream is cut, five seconds after the workers have left. Every create that it got an answer to is stored. |
| `handover` | `no other node could take over all shards of this one` | `err` says why. The other nodes elect a leader when this one is gone, and the shards take no writes for a second or two until then. [Look at the members](#see-the-members) before you stop the next node. |
| `sync` | `this node waits for its disk` | There was a second signal, and the disk is behind. The node waits until the time in `until` at most. A third signal ends it at once and can lose its last writes. |

A node that has closed its stores ends with status 0. When it has not, or when its last
sync has failed, it ends with status 1 and says why on the standard error:

| The error begins with | What it means |
|---|---|
| `the server has not closed its stores within` | The time was over, as a rule while a store waited for a compaction. Nothing is lost, unless the next error is there too. |
| `the last writes can be lost` | The last sync of a store has failed, or the disk has not come to it in time. Look at the disk. A single node may have lost what it acknowledged since [the sync before](storage-safety.md#when-an-acknowledged-write-is-on-the-disk). In a cluster the other nodes have it. With `fsyncOnCommit: true` there is no such error, because nothing waits for a last sync. |

## Add a node

A cluster of three keeps serving when one node fails, a cluster of five when two
do. Four nodes tolerate no more than three, so grow by two.

1. Give the new node the settings of the others, with the same `numShards`, and
   change these:

   ```yaml
   raft:
     enabled: true
     selfId: node-4                   # no member has this ID
     muxEnabled: true                 # as on the other nodes
     bindAddr: ":7000"
     peers: {node-4: "node-4:7000"}   # the address that the others dial
     join: ["http://node-1:8080", "http://node-2:8080"]
   ```

   `raft.join` (`RAFT_JOIN`, separated by commas) has the HTTP addresses of
   members, and the node must not set `raft.bootstrap`. Without `raft.muxEnabled`
   the others dial `raft.bindAddr`, so that has to be an address and not a port
   alone.

   With [TLS between the nodes](security/transport.md#raft) the node needs a
   certificate of the same CA. When the addresses in `raft.join` begin with
   `https://`, it needs `raft.peerHTTPCAFile` like the others. Without TLS it
   needs `raft.allowInsecure: true` like the others, or it
   [does not start](security/transport.md#what-stays-plaintext).
2. Start it with an empty data directory. It asks the members whether its release
   can run in their cluster, and waits. `GET /livez` answers `200` and `GET
   /readyz` answers `503`. A rolling update stops in front of such a node until
   you have added it. Its log has the command for the next step. Fill in the last
   value, the HTTP address of the node, when the log has a placeholder there: the
   node only knows it from its own entry in `raft.peerHTTPAddrs`.
3. Run that command:

   ```
   $ codeq cluster add node-4 --raft-addr node-4:7000 --http-addr http://node-4:8080
   node-4 is a member of the cluster and votes in all 4 shard groups
   ```

The node gets the state of all shards while the cluster serves. It counts for the
quorum only once it has everything. The command waits for that, up to ten minutes
or `--timeout`; when the time runs out, the node goes on, and the same command
waits again. Under full load, or with a slow disk, the node can take long to catch
up. Nothing is lost by it: repeat the command, or wait for a quieter hour.

The other nodes need no new setting: they get
[the addresses](#the-addresses-of-the-nodes) with the command. `raft.join` can stay
where it is, because a node that has data does not read it.

To give up, stop the `add` command first and then remove the node.

## Remove a node

```
$ codeq cluster remove node-4
node-4 is no member of the cluster any more
```

It does not matter whether the node runs. A leader hands its groups over before it
goes, and the workers and producers on the streams of the node are told to leave.
Afterwards stop the node and delete its data directory. Until then it answers
`503` and closes the connection, so that a load balancer leads the client to another
node. Its log says that it was removed.

**Remove a node before you switch it off for good.** A member that is only switched
off still counts. When two of five are, every write needs all of the other three,
and the next failure stops the cluster.

The command answers `quorum_at_risk` when too few members would be left that can
confirm a write. The message says which of two cases it is:

- `bring the missing voters back, or remove them first`: another member is down.
  Remove the one that is down, not one that runs. A member that has just started
  again needs a moment before it gets the log. When the message names such a one,
  wait a few seconds and repeat the command.
- `force=true removes it all the same`: the members that are left can decide, but
  the next failure stops them. A node that is well can be too slow for a moment, and
  then it looks like one that is down. So when the message names one that runs, wait
  a few seconds and repeat the command, without `--force`. Going from two nodes to
  one names nobody, and there the answer stays. Add `--force` if you want that.

Going from three healthy nodes to two needs no `--force`, although two nodes
tolerate no failure. To move a node, add the new one before you remove the old one.

## Replace a node

**It still runs:** add the new node under a new ID, then remove the old one.

**It is dead, or its data directory is lost.** A node that starts empty is a new
node, also when it has the ID of an old one. It does not know which writes it has
confirmed, nor whom it has voted for, so the cluster has to forget the old one
first:

1. Check with `codeq cluster members` that the others answer.
2. Remove the old member: `codeq cluster remove node-3`.
3. Start the node with an empty data directory and the settings of the old one. If it
   runs already, leave it running.
4. Add it: `codeq cluster add node-3 --raft-addr node-3:7000 --http-addr
   http://node-3:8080`.

A node that comes back without its data before you have removed it [finds that out by
itself](storage-safety.md#a-node-that-starts-with-an-empty-data-directory). It answers
`503` until it is added, and `codeq cluster members` says about it `its data directory
was empty when it started`. For this it asks the nodes in its `raft.peerHTTPAddrs`. If it
does not have that setting, start it only after step 2, and [with
`raft.join`](#add-a-node).

If the old machine may start again with its old disk, give the new one another ID.
There must never be two nodes with the same one.

## Move the leadership

```
$ codeq cluster transfer node-2
node-2 leads all 4 shard groups
```

Without an ID the member that suits best gets the leadership. Clients notice
nothing but a short wait. You do not need this before you [stop a node](#stop-a-node):
it does the same by itself.

## One leader for every shard

With `numShards` above 1 each shard elects its own leader, and after a failure these
are often different nodes. A claim only finds the tasks of the shards that its node
leads, and a message to a topic waits until one node leads the shards that it needs,
which are all of them for a message with an ID of the publisher's. So the nodes bring
the leaders back together: three seconds after the last
election, each node hands the shards that it leads to the leader of the first shard, one
after the other. After a failure one node leads them all again within about 8 seconds.

A shard takes no writes for some milliseconds while it moves. A write over HTTP that
comes just then waits for the new leader, and gets `503` `leader_unavailable` only if
there is none after two seconds. A claim over HTTP that waits goes on at the new leader,
with the rest of its wait.

While one node leads every shard, nothing is handed out from a queue once the request
to [pause](../README.md#pause-resume-and-purge-a-queue) it is answered. When several
nodes lead, each stops as soon as the pause has reached it, normally within a tenth of
a second.

A shard stays where it is while the other node cannot take it, because that one has no
vote yet, lacks the newest writes, or does not answer `200` on `/readyz`. The log says
so once, as `codeq_shard_handover_waits`, and the shard moves when the node is ready.
When a handover fails, or the other node loses the shard again soon, the next one comes
later each time, up to ten minutes. The metric
[`codeq_raft_handovers_total`](observability.md#raft) counts all of them.

To leave every shard where it was elected, for example to spread the work of the
leaders, set `raft.keepLeadersTogether: false` (`RAFT_KEEP_LEADERS_TOGETHER`) on every
node. Then a worker has to ask every node: one that leads a part of the shards has only
their tasks, and one that leads none answers a claim with `503`. A message to a topic
with [subscriptions](subscriptions.md#several-shards) is refused with `503` too, unless
one node leads the shards that it needs: the first one and all those that get a task
of it, and every shard when the publisher has named the message.

## The addresses of the nodes

- **The Raft address** is part of the membership: the one from `raft.peers` when the
  cluster was formed, or the one of `codeq cluster add`. `raft.peers` is not read
  again afterwards. To change the address of a node, remove it and add it again.
- **The HTTP address** of another node is the one in `raft.peerHTTPAddrs`, or else
  the one it was added with. So a node that is named in `raft.peerHTTPAddrs` can
  only be added with that address; to replace it by one at another address, change
  the setting on every node that has it. No node works the address out from where it
  listens: with [`bindAddr`](../deploy/config/README.md#the-http-listener) a node
  chooses the address of its HTTP listener, and the URL that the others have for it
  has to lead there.

When you change HTTP addresses in the settings, run `codeq cluster add` for any
member once more, with the addresses it has now. That brings what the cluster has
stored about all of them up to date, and nodes that were added later know the others
only from there.

## A node that is not ready

The log of a node that answers `503` on `/readyz` names the check that failed:

| The log says | What to do |
|---|---|
| `this node belongs to no cluster and waits to be added to one` | [Add it](#add-a-node). If it was a member before and has lost its data, [remove it first](#replace-a-node). |
| `this node holds nothing of a cluster and asks the others whether it was a member before; still without an answer: …` | Start the nodes that it names. If they run, the log has the reason why each did not answer: this node has to reach them over HTTP. |
| `no node has formed the cluster yet: this one waits for the one that has raft.bootstrap` | In a [new cluster](#start-a-new-cluster) set `raft.bootstrap: true` on one node, and restart it. **Do not do that if the cluster had tasks**: all of its nodes have started with empty data directories. Stop them, put the right directories back, and start them. If those are lost, [restore a backup](recovery.md). |
| `this node belongs to no cluster yet: the node that forms the cluster has not contacted it` | In a [new cluster](#start-a-new-cluster) start the node with `raft.bootstrap`, and check that its `raft.peers` has this one. To join a cluster that is there already, the node needs [`raft.join`](#add-a-node). |
| `this node has no vote in its cluster` | It is being added or removed. Wait; if the command was interrupted, repeat it. |
| `this node is not a member of its cluster: it was removed` | Stop it and delete its data directory. To use it again, start it empty and add it. |
| `no leader known`, on this node only | Look for it in `codeq cluster members` on another node. A node that was down while it was removed does not know that it was. |
| `no leader known`, on every node | [The quorum is lost](#when-the-quorum-is-lost-for-good), for a moment or for good. |
| `shard 2: 1240 entries behind` | It was away and catches up. Wait while the number gets smaller, and otherwise [see what you can do](upgrading.md#when-a-node-does-not-catch-up). |
| `the leader has not said yet how far the log is` | It has just started. The leader tries a node that was away every ten seconds or more often. If it takes longer, look at the network between the two. |
| `loading a snapshot` | It was away for so long that the leader does not have the log any more, and gets the whole shard. Until it has all of it, it answers requests about tasks with `leader_unavailable`. Wait. |
| `applying its log again` | It could not go on from what its store held, for [one of these reasons](storage-safety.md#restart-of-a-raft-voter). Until it has everything again, it answers requests about tasks with `leader_unavailable`. Wait. It needs a leader for that. |
| `this node cannot join the cluster of …`, and the server ends | It runs a release that the cluster has moved past. Install the one of the others. |
| `the data directory holds tasks from before this node had raft.enabled`, and the server ends | A cluster does not take over the tasks of a single node. Give the node an empty data directory to join, or take `raft.enabled` away to get to its tasks. |

## When the quorum is lost for good

A cluster takes no writes while half of its members or more are away: two of three,
three of five. When they come back, it goes on by itself and nothing is lost. The
steps below are for the case that they never do. They can cost
[some of the last writes](#5-know-what-may-be-missing).

### 1. Make sure that the quorum is gone

Ask each node that still runs, and not a load balancer:

```
$ codeq cluster members --base-url http://node-1:8080
GROUP  MEMBER  ROLE   RAFT ADDRESS  HTTP ADDRESS        APPLIED  LAST CONTACT
0      node-1  voter  node-1:7000   http://node-1:8080  4711     -
0      node-2  voter  node-2:7000   http://node-2:8080  4708     -
0      node-3  voter  node-3:7000   http://node-3:8080  -        -  http://node-3:8080 has not answered: …
0      node-4  voter  node-4:7000   http://node-4:8080  -        -  http://node-4:8080 has not answered: …
0      node-5  voter  node-5:7000   http://node-5:8080  -        -  http://node-5:8080 has not answered: …
```

- **Every group has a `leader`**: the quorum is there. [Remove](#remove-a-node) the
  dead nodes, and stop reading here.
- **No node shows a leader, for more than half a minute**: the quorum is gone.

Then look at every node that does not answer.

- **Its data directory still exists**: bring it back, on another machine if you have
  to, with the same ID and addresses. One node is often enough, and nothing is lost.
- **You cannot reach it, and do not know whether it runs**: it may be serving your
  clients together with the others that you cannot reach. Switch it off, or wait for
  the network. Do not go on.
- **It is switched off and its data is gone**: it is lost. Go on if so many are lost
  that less than a majority is left.

A node about which the list says `its data directory was empty when it started` is lost
too. Leave it running.

### 2. Tell one node

Pick one node that is left. Its list of members has to name every other node that is
left. Usually all of them do; one that was down when a node was added may not.

Give up every lost node there, one after the other, and talk to that node only:

```
$ codeq cluster remove node-3 --force --base-url http://node-1:8080
$ codeq cluster remove node-4 --force --base-url http://node-1:8080
$ codeq cluster remove node-5 --force --base-url http://node-1:8080
node-5 is still a member, because the cluster has lost its quorum
node-1 goes on with node-2 when it starts the next time and leaves node-3, node-4, node-5 behind, which must never come back with the old data directory
...
```

Read the last answer. After `goes on with` it has to name every node that is left,
and after `leaves` every lost one. If a node that is left is missing, do not restart
this node; start again with another one.

**Restart that node within the hour.** Nothing has changed until then: the order does
not count any more after an hour, or once there has been a leader.

A node that answers is not lost, so the command refuses to give it up: `it answers
at …`. If it keeps waiting, a group still has a leader. That can be after a change of
the members that was interrupted: stop the other nodes that are left, and repeat it.

### 3. Let the others follow

They need no order. Each of them may have writes that the others lack, so the node
that you have restarted serves nothing until all of them go on with it.

- The other nodes notice it within seconds. Each writes `the cluster has gone on
  without node-3, node-4, node-5 …: this node has to start again to do the same`, and
  ends. Kubernetes or systemd start it again; **if nothing does that, start it
  yourself**.
- Once all of them have started again, they elect a leader and serve.
- `codeq cluster members` on the first node says whom it still waits for. If one of
  them does not come back either, stop it for good and give it up like the others:
  `remove --force` on the first node, and restart that one.

Then clean up and grow again:

1. Repeat the `remove` commands, now without `--force`. They delete what the cluster
   still has stored about the lost nodes.
2. [Add nodes](#add-a-node) until you have three again. Two tolerate no failure.

### 4. Never start a lost node with its old data

A lost node knows nothing of all this. If it starts again, for example because the
power is back, it asks the others. When one that has gone on answers, it writes
`node-1 has gone on without node-3 …` and ends. Until it has reached one, it takes
requests, and enough lost nodes together confirm writes. **Those writes are lost.**
Keep lost nodes switched off, or away from your clients.

To use the machine again, empty its data directory first. Then it is
[a new node](#add-a-node).

**You have given up nodes that were alive?** They stop when they reach the node that
has gone on, and their data stays as it is. Decide which of the two you keep before you
empty anything: compare `APPLIED`, and remember who has served your clients. To keep
the nodes that were given up:

1. Stop the node that has gone on, and all that went on with it. What they have
   written since is lost.
2. Start the others. They go on from where they were.
3. Remove the nodes of step 1, empty their data directories and add them again. **They
   must not start with the old data**, or the others stop again.

**`one of the two has missed a change of the members and has to be given up`** means
that two of the nodes that are left know different members, and the message says which.
Stop the one that knows fewer for good, and begin with step 2 on the other one, where
you give up the first one as well.

### 5. Know what may be missing

- **Writes that only lost nodes had.** A write is acknowledged once more than half of
  the members have it. Usually the ones that are missing are from the last moments. If
  the nodes that are left had been behind, it is everything since then.
  - When one or two nodes are left, everything that one of them has is kept.
  - When more are left, a write that only the smaller part of them has can be missing
    too.
- **The last writes of a node that was killed or lost its power**, if you have turned
  `fsyncOnCommit` off ([when a write is on the disk](storage-safety.md#when-an-acknowledged-write-is-on-the-disk)).
- **What lost nodes have written** after the others went on without them.

What this means for your clients:

- A task whose create is missing does not exist, although the producer has an answer. A
  producer that sends its last tasks again, with the same `taskId` or
  `idempotencyKey`, creates only the missing ones.
- A task whose result is missing is handed out again. Workers see it a second time.

The cluster keeps a record of whom it has gone on without. `GET /version` shows it in
`losses` and `stayed`, and the Raft terms in the log are above 4,294,967,296 for each
lost node from then on. Both are meant to be so.

## The routes

The commands use these routes of the HTTP API. They need the scope `codeq:operator`.

| Route | What it does |
|---|---|
| `GET /v1/codeq/admin/cluster/members` | The members of each shard group, as in the table above. |
| `POST /v1/codeq/admin/cluster/members` with `{"id": "node-4", "raftAddr": "node-4:7000", "httpAddr": "http://node-4:8080"}` | Adds a node and waits until it votes, for two minutes or `?timeoutSeconds=` (1 to 3600). |
| `DELETE /v1/codeq/admin/cluster/members/{id}` | Removes a node. `?force=true` is `--force`. |
| `POST /v1/codeq/admin/cluster/transfer` with `{"to": "node-2"}` or without a body | Moves the leadership. |

A change leaves a record in the [audit trail](audit.md#actions).

A change answers `200` with `{"id": "node-4", "groups": 4, "changed": true}`. `changed`
is `false` when there was nothing to do. A forced removal without a quorum answers
`202`, and `recovery` says what comes with the next start.

`leader_unavailable` and `member_not_ready` say that the change is not finished: send
the same request again. `member_refused` and `quorum_at_risk` stay until you have done
what the message says ([errors](errors.md)). But a node that is too slow for a moment
looks like one that is down. If `quorum_at_risk` names a node that runs, or
`member_refused` says that such a node `cannot lead group 0`, wait a few seconds and
send the request again.

The [OpenAPI document](api.md) has every field and every answer.

The routes under `/v1/codeq/admin/cluster/node` are for the nodes, and can change in
any release. The node that carries out a change calls the others with the token of your
request.
