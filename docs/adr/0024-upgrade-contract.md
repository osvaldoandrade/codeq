# ADR 0024: Upgrade contract: data format marker, cluster version gate, mixed-version tests

- **Status**: Superseded by [0029](0029-a-release-stands-alone.md)
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: [roadmap to 1.0](../roadmap-1.0.md) item O9

Code references are to `main` at `095589c`.

## Context

**A data directory does not say what it holds.** The number of shards
comes from configuration and decides both the directory layout (`<path>`
for one shard, `<path>/shard<i>` for more,
`internal/bootstrap/server/application_pebble.go:276-281`) and where a
task lives (a hash of its ID modulo the number of shards,
`internal/storage/adapter/pebble/sharded_task_repository.go:64-68`).
Starting a node with a different number is accepted, and every task
already stored becomes unreachable. Nothing records a format version
either, apart from the snapshot stream, which carries version 1 and
refuses any other (`internal/raft/snapshot.go:154-155`).

**Each replicated feature has its own switch.** `raft.topicCatalogProtocol`
and `raft.scheduleCatalogProtocol` (`pkg/config/config.go:164-170`) must be
set to `v1` on every peer after all of them run a build that understands
the feature. Left unset, the feature answers `503`. Set too early, an old
peer receives log entries it cannot apply. The roadmap adds at least six
more replicated record types (queue state, cancellation, subscriptions,
callbacks, audit, members); a switch for each does not scale past two.

**Mixed versions are never tested.** No test runs two builds in one
cluster. ADR 0015 had to document by hand a rollback that crash-loops every
voter when a queue is deep; no test would have caught it.

## Decision

**A marker in every data directory.** Each shard's store holds one record,
written when the directory is first opened:

```json
{"formatVersion": 1, "numShards": 4, "shardIndex": 2,
 "clusterId": "…", "createdBy": "0.7.0"}
```

At open the server refuses to start when `numShards` or `shardIndex`
differs from its configuration, or when `formatVersion` is newer than it
knows; the error names the mismatch. A directory that holds data and no
marker is adopted once: the marker is written from the current
configuration and a line is logged. Changing the number of shards is not
done by editing configuration; it needs an offline tool, which is planned
after 1.0.

**One cluster version replaces the per-feature switches.** The cluster
holds a single replicated integer, the cluster version: the newest feature
set that every member can apply. Each build declares the range it
supports. A feature with a replicated format checks `clusterVersion >= N`
where it used to read a configuration string.

- The leader raises the version by itself once every member of the Raft
  configuration reports a build that supports the next one. Members report
  their build on `GET /version` at their HTTP address.
- `raft.maxClusterVersion` pins the version, for an operator who wants to
  keep the option of rolling back.
- `topicCatalogProtocol` and `scheduleCatalogProtocol` are honored for one
  more release and then ignored with a warning.

**What an upgrade may assume.**

- Adjacent minor versions work together in one cluster: a build of version
  N runs correctly as follower and as leader next to builds of N-1, at the
  cluster version of N-1. Skipping a minor is unsupported.
- Rolling back from N to N-1 is supported until the cluster version is
  raised. After that it needs a restore from backup (ADR 0023).
- `UPGRADING.md` states, for each release, the steps, what the version
  raise enables and when the rollback window closes.

**The storage engine's format is pinned.** Pebble's format version is set
explicitly and raised only together with the cluster version, so a binary
upgrade alone never rewrites the store in a way the previous binary cannot
open.

**The contract is tested.** A CI job builds the latest release tag and the
current commit and runs a three-node cluster under load through the
sequence: one new node with two old, two new with one old, three new,
version raise. A second run rolls back before the raise. Both assert that
no acknowledged task is lost and none completes twice without a lease
expiry in between.

## Consequences

- The gate lands in v0.7.0, the first release whose features add
  replicated records (queue state, cancellation, the finished index).
- A wrong shard count stops the server at startup instead of hiding data.
- Operators stop editing a protocol string per feature; a rolling upgrade
  turns features on when the last node arrives.
- Every release pays for one more CI job, and for keeping N-1
  compatibility in mind when a replicated format changes.
- A new replicated record type costs one cluster version, not one
  configuration key.
- Once the version is raised, the way back is a restore. `UPGRADING.md`
  and the release notes say so for each raise.

## Alternatives considered

- **Keep one switch per feature**: each new feature adds a step that an
  operator can forget or take too early.
- **A set of named feature flags instead of one integer**: more flexible,
  and the number of combinations to test grows with every flag.
- **No gate; require operators to upgrade every node first**: this is
  what the per-feature switches were added to prevent.
- **Detect the shard count from the directory layout**: it fails for the
  move between one shard and several, which changes the layout itself.

## Open questions, settled

Settled on 2026-12-25, when the roadmap was started. They hold unless a later
ADR changes them.

1. Should the leader raise the cluster version by itself (proposed), or
   wait for an operator command?

   *Answer*: By itself. `raft.maxClusterVersion` is there for an operator
   who wants to hold it back.

2. Is one minor of compatibility enough, or should N-2 work as well?

   *Answer*: One minor is enough. Every version supported is a version
   tested on each change.

3. Should the marker be written by v0.7.0 for all existing directories on
   first start, as proposed, or only by an explicit command?

   *Answer*: On first start, for every existing directory, with a line in
   the log.

## References

- ADR 0015 (its Rollback section).
- ADR 0023 (backup and restore).
- ADR 0017 (what 1.0 promises to keep stable).
