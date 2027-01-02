# ADR 0033: eben stores the data

- **Status**: Accepted
- **Date**: 2027-01-02

## Context

The Go server stores its data in Pebble v1.1.5. Pebble is a Go library. eben is a port of
Pebble v2.1.7 to Rust, with the same file formats and algorithms. It opens the formats 13
to 24 of Pebble, and the stores of codeQ have format 1. So a store of a Go server cannot be
opened, whatever else is decided.

eben has not been used in production. So a small part of codeQ came first: to create, claim
and finish a task over HTTP, on one store.

| On one machine with 16 cores (macOS, arm64), one store | Go | Rust |
|---|---|---|
| Requests a second, 384 clients, without `fsyncOnCommit` | 78,000 | 107,000 |
| p99 of a claim there | 31 ms | 14 ms |
| CPU of the server for a request | 50 µs | 30 µs |
| Requests a second, 96 clients, with `fsyncOnCommit`, median of 6 runs | 7,900 | 9,200 |

The machine had other work, and the last line moves by half between runs: it says that
the two are alike. The part does less for each request than the Go server, so the first
lines are room for the rules that are still missing, and no promise. Linux was not measured.

- After `kill -9` under load with `fsyncOnCommit`, no acknowledged task was missing (4 runs,
  26,000 tasks). Without it 13 of 296,000 were, from the last 100 ms.
- When the disk was taken away under load, the process ended with an error, with
  `fsyncOnCommit` and without.
- When the disk was full, the process ended within a second of the first write that did not
  fit, without another request.

## Decision

1. **Every store is an eben database**, and the keys and values in it are those of today.
   The number of the data format becomes 4.
2. **Only `codeq-engine` knows eben**, and the crates that eben consists of. `deny.toml` and
   `crates/codeq-testkit/tests/layers.rs` refuse them to every other crate.
3. **The format of the files is set by codeQ** and is a part of the data format: version 20,
   the first in which damage at the end of the log can be told from a write that was
   interrupted. A new version of eben never raises it by itself.
4. **A log that cannot be written ends the process.** Pebble ended it itself. eben returns an
   error, and `codeq-engine` passes it to the one who owns the process. A server that went on
   would acknowledge writes that it cannot keep. So every error counts as a lost log, except
   the few that refuse a batch for what it is, and so does a panic in a thread of the store.
5. **One thread for each store commits**, and merges up to 64 waiting batches into one
   commit, as the Go server does.
6. **eben stays private.** It is a dependency on a commit of its repository. The workflow
   that builds codeQ reads it with a key that can do nothing else, `EBEN_DEPLOY_KEY`. The key
   is on the disk only while Cargo fetches, before any code of a dependency runs.

## Consequences

- Who cannot read the repository of eben cannot build the server. They can use its images
  and binaries, and can build the Go SDK.
- The workflow with the key does not run for pull requests
  (`TestPullRequestsGetNoRights`). It runs for a push, which needs the right to write, so a
  maintainer pushes the branch of a contribution after having read it.
- Nothing that contains the source of eben goes into a cache or an artifact: a pull request
  of a stranger can read both.
- A defect of eben is fixed there, and arrives with a new commit in `Cargo.toml`.

## Alternatives considered

- **RocksDB, or a storage engine written for Rust.** Much of `internal/storage` relies on how
  Pebble behaves: what a failed sync leaves behind, when a deleted range frees its space, what
  a checkpoint shares with the store, how a batch is encoded for the Raft log. With a port of
  Pebble those rules hold, and its tests were ported with it. With another engine each would
  have to be found and checked again. They were not measured.
- **Convert the stores of Go servers.** It needs Pebble v2 in a tool of its own, for
  installations that [0029](0029-a-release-stands-alone.md) does not promise anything.
