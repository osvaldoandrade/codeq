# ADR 0035: Crates, layers and dependencies

- **Status**: Accepted
- **Date**: 2027-01-02

## Context

`depguard` keeps the packages of the Go server apart: the rules of `internal/core` import no
storage and no transport. The Rust workspace needs a guard of the same kind, and an answer to
a question that Go does not ask: which code may be `async`, and what may block.

## Decision

### Layers

Each crate under `crates/` names its layer in its `Cargo.toml`, as
`package.metadata.codeq.layer`.

| Layer | Crates | May use |
|---|---|---|
| base | `encoding`, `domain` | base |
| platform | `telemetry`, `config`, `tls`, `ratelimit` | base, platform |
| rules | `core`, `cluster`, `authz`, `dispatch`, `ports` | base, rules |
| engine | `engine`, `keys`, `store`, `raft`, `consensus` | base, platform, rules, engine |
| application | `app`, `callbacks`, `membership` | base, platform, rules, application |
| edge | `auth`, `forward`, `http`, `grpc`, `proto`, `client` | base, platform, rules, application, edge |
| binary | `server`, `cli` | everything but test |
| test | `testkit` | everything; used by tests only |

The application and the edge do not know the engine. They use the traits of `codeq-ports`,
and `codeq-server` puts the store behind them.

From outside of the workspace, the base and the rules use only what a list names: libraries for
JSON, time, IDs and errors, and nothing that talks to a network, a disk or a store.

`crates/codeq-testkit/tests/layers.rs` checks the table and the list, that only `codeq-engine`
uses eben, and that `codeq-cli` contains no storage.

### Async and threads

1. The edge, the application and the store are `async`, on tokio. The traits of the ports are
   object-safe with `async-trait`.
2. A read of one key runs where it is called. It is a few microseconds, mostly from memory.
3. A commit is sent to the thread of its store, and the caller waits without blocking.
4. What takes longer, such as a walk over many keys, a backup, or opening and closing a store,
   runs in `spawn_blocking`.
5. **What has begun to change something is not dropped.** A handler ends when its client goes
   away, at any `await`. In Go the function runs on, and much of what a change does comes
   after its commit: to grant the lease, to tell a waiting worker, to count. So a change
   runs in a task of its own, and is cancelled only through a token that it looks at itself.

### Dependencies

One library for each purpose: tokio, axum and tonic for the network, rustls for TLS, serde for
JSON and YAML, jiff for time zones, thiserror for errors, tracing for logs and traces,
prometheus for metrics, clap for the command line. A further one needs a reason in the
pull request that adds it. `unsafe` code is forbidden in every crate: the same test checks that
each has the lints of the workspace.

## Consequences

- A dependency that points upwards fails the build, and the test names both crates.
- Two crates more than one would expect, `codeq-ports` and `codeq-keys`, exist so that the
  application can be tested without a store, and the keys without an engine.

## Alternatives considered

- **Blocking code below the edge, on a pool of threads.** A claim can wait for 30 seconds, and
  there can be thousands of them. Each would hold a thread.
- **Fewer, larger crates.** A module cannot be kept from using another one of its crate, so the
  layers would be a convention.
