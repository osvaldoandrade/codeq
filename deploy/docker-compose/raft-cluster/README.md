# 3-node codeq cluster with raft replication

Spins up three codeq processes joined into a raft cluster. Every Pebble
write is consensus-replicated across the three replicas; the leader
fails over automatically when a node dies. A write is acknowledged once it is
on the disks of two of them, so it survives a crash of all three.
[`docs/storage-safety.md`](../../../docs/storage-safety.md#when-an-acknowledged-write-is-on-the-disk)
says what that costs and how to turn it off.

The template uses the **mux transport** (`RAFT_MUX_ENABLED=true`) so
every shard's raft group shares one TCP port per node: a container has
the ports 8080 (HTTP), 9091 and 9092 (the gRPC streams of workers and of
producers) and 7000 (raft), regardless of how many shards are configured.

It also wires `RAFT_PEER_HTTP_ADDRS` so a write that lands on a follower
is forwarded in-process to the leader and the client gets the leader's
answer directly. Followers never answer `307`; when they know no configured leader
for two seconds they answer `503` `leader_unavailable` with `Retry-After: 1`. If the
forwarded request already reached the leader and then timed out or the
connection broke, the outcome is unknown: `504` `leader_forward_timeout` or
`502` `leader_forward_interrupted`. So is a write that the leader had in its
log when it lost its quorum: `504` `outcome_unknown`. None of the three has a
`Retry-After`; retry a create only with the same `taskId` or
`idempotencyKey`. See [`docs/errors.md`](../../../docs/errors.md).

[`docs/storage-safety.md`](../../../docs/storage-safety.md) says what a cluster
can lose and how a node restarts, and
[`docs/resilience.md`](../../../docs/resilience.md) how its promises are tested.

## Quick start

```bash
# Bring the cluster up. The compose file defaults to
# ghcr.io/osvaldoandrade/codeq-service:latest, pulled automatically.
# node-a bootstraps once all three run; node-b and node-c join via raft
# replication of the initial configuration.
docker compose -f deploy/docker-compose/raft-cluster/compose.yaml up -d

# To run against a locally-built image instead:
#   docker build -t codeq-service:local .
#   CODEQ_IMAGE=codeq-service:local docker compose -f ... up -d

# All three nodes are reachable:
AUTH='Authorization: Bearer dev-token'
curl -s -H "$AUTH" http://localhost:8080/v1/codeq/raft/status | jq .   # node-a
curl -s -H "$AUTH" http://localhost:8081/v1/codeq/raft/status | jq .   # node-b
curl -s -H "$AUTH" http://localhost:8082/v1/codeq/raft/status | jq .   # node-c
```

The status endpoint reports which node is leader for each raft group.
With the default single-shard config there is exactly one group.

## Producing tasks

Submit a task to any node and watch it replicate:

```bash
curl -s -X POST http://localhost:8080/v1/codeq/tasks \
  -H 'Authorization: Bearer dev-token' \
  -H 'Content-Type: application/json' \
  -d '{"command":"GENERATE_MASTER","payload":{"k":"v"},"priority":5}'

# Read the same task back from node-b (local read, replicated state):
curl -s http://localhost:8081/v1/codeq/tasks/<id> \
  -H 'Authorization: Bearer dev-token' | jq .
```

A follower forwards the write to the leader, so the client does not have to
know which node leads.

A [gRPC stream](../../../docs/streams.md#in-a-cluster) is not forwarded. A node that
does not lead ends it with `not_leader` and names the address of the leader, for a
client on this machine: `localhost:9091` when it is node-a, `localhost:9191` for node-b
and `localhost:9291` for node-c. Producers use 9092, 9192 and 9292.

## Testing failover

```bash
# Find the current leader.
curl -s -H "$AUTH" http://localhost:8080/v1/codeq/raft/status | jq -r '.groups[0].leaderId'

# Kill it, here node-a.
docker compose -f deploy/docker-compose/raft-cluster/compose.yaml kill node-a

# The other two elect a new leader within a few seconds. Repeat this until it
# names one of them.
curl -s -H "$AUTH" http://localhost:8081/v1/codeq/raft/status | jq -r '.groups[0].leaderId'

# Submit a write to either of them; it lands and replicates.
```

With `stop` instead of `kill` there is no election: the node hands the leadership over
before it ends. Its log says how, in the lines with `codeq_drain`.
[`docs/cluster-operations.md`](../../../docs/cluster-operations.md#stop-a-node) has the
steps.

## Adding, removing and replacing nodes

`codeq cluster` does that while the cluster runs, with a token that has the scope
`codeq:operator`. The `dev-token` of this template does not have it.
[`docs/cluster-operations.md`](../../../docs/cluster-operations.md) has the steps, also
for a cluster that has lost two of its three nodes for good.

## Certificates

The nodes of this template talk to each other in plaintext, inside the network
that Docker Compose creates for them, and the port of Raft is not published.
`RAFT_ALLOW_INSECURE: "true"` says that this is meant: without it a node does not
start, because other containers can reach the port. For nodes on several machines,
give them certificates and take the variable out:
[`docs/security/transport.md`](../../../docs/security/transport.md#raft).

## Upgrading

Replace one node at a time and wait for `GET /readyz` before the next. The
steps, and when a release needs empty volumes instead, are in
[`docs/upgrading.md`](../../../docs/upgrading.md).

## Going multi-shard (M2)

For per-shard raft groups (one group per Pebble shard), add
`"numShards": 4` to `PERSISTENCE_CONFIG` before the first start: the number
cannot be changed for volumes that hold data, and a node refuses to start with
another one ([the data directory](../../../docs/upgrading.md#the-data-directory)).
To try it on this template, delete the volumes first
(`docker compose -f deploy/docker-compose/raft-cluster/compose.yaml down -v`).
With the mux transport
already enabled (`RAFT_MUX_ENABLED=true`), no port-range changes are
needed — every shard's raft group shares port 7000, demuxed by group
ID prefix. The four raft groups, each with a member on every node, come up
on one listener per node.
