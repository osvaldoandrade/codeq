# ADR 0034: A Raft of our own, after hashicorp/raft

- **Status**: Accepted
- **Date**: 2027-01-02

## Context

The Go server replicates each shard with hashicorp/raft v1.8.0. Much of `internal/raft`
depends on how that library behaves and not only on the protocol: one fsync for the entries
of a group commit, the pipeline of a follower, when a leader steps down, how a snapshot is
sent and taken over, what a voter says before it has joined. 41 test files pin it down.

## Decision

`codeq-raft` is a port of hashicorp/raft v1.8.0. It knows nothing of codeQ: no task, no
store, no shard. `codeq-consensus` uses it as `internal/raft` uses the original.

1. **The behaviour is that of the original**, and its tests are ported with it. What codeQ
   does not use is left out: the protocol versions before 3, the in-memory stores outside
   tests, and the metrics of its own format.
2. **It speaks the protocol of the original on the wire.** That is for one purpose: a test
   runs a cluster with Go and Rust nodes. A cluster in use never mixes them, because their
   data formats differ ([0024](0024-upgrade-contract.md), [0029](0029-a-release-stands-alone.md)).
3. **The crate is under the MPL-2.0**, the licence of the original, and says in its files
   where they come from. The rest of codeQ stays under the MIT licence. `deny.toml` allows
   the MPL-2.0 for this crate only.

## Consequences

- Consensus is our code, and so are its defects. The crate is checked with the tests of the
  original, with Loom where threads share memory, with the cluster of both kinds of nodes,
  and with the fault injection of `internal/chaos`.
- A change to a file of `codeq-raft` is published under the MPL-2.0.

## Alternatives considered

- **openraft.** It is asynchronous throughout and has its own ideas of a log, a snapshot and
  a change of members. Each rule of `internal/raft` would have to be found again in
  another shape, with no cluster of both kinds to compare with.
- **raft-rs.** It is the core of the protocol only. The transport, the pipeline, the
  snapshots and the group commit, which most of the tests are about, would be ours anyway.
