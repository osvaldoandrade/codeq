- Nodes can be added to a Raft cluster, removed from it and replaced while it
  serves tasks, and an operator can move its leadership. `codeq cluster members`,
  `add`, `remove` and `transfer` do that, and so do the routes under
  `/v1/codeq/admin/cluster`. They need a token with the scope `codeq:operator`,
  which `codeq:admin` does not include.
  [Operating a cluster](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md)
  is the guide ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- A node that is to join starts with an empty data directory and with members of the
  cluster in `raft.join` (`RAFT_JOIN`). It answers `503` on `/readyz` until it is
  added, and votes once it has the state of every shard
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- **Replace a node that has lost its data directory in this way too.** Started empty
  without `raft.join` it votes at once, although it has forgotten which writes it has
  confirmed, and one of them can be lost
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- Changing the members and moving the leadership turn on at cluster version 3, which a
  cluster reaches by itself once every node runs v0.8.0 or later
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- `codeq cluster remove --force` lets a cluster go on that has lost its quorum for
  good, at any cluster version. It can cost the last writes, so read
  [the steps](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#when-the-quorum-is-lost-for-good)
  first. The nodes that were given up must never start again with their old data
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- In Raft mode `/readyz` and `/healthz` have a check `membership`, `/version` says
  whom the cluster has gone on without (`losses`, `stayed`), and each group in
  `/v1/codeq/raft/status` has the `standing` of the node. A node that is not a member
  of its cluster answers all requests for tasks with `503` `leader_unavailable`
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- Three new error codes: `member_refused`, `quorum_at_risk` and `member_not_ready`
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- Add `raft.join` to a configuration file only for v0.8.0 or later. An older server
  refuses to start with a key that it does not know
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
