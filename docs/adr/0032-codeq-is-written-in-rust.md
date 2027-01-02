# ADR 0032: codeQ is written in Rust

- **Status**: Accepted
- **Date**: 2027-01-02

## Context

The server and the command line are 72,000 lines of Go with 2,950 tests. The project
moves them to Rust. What can go wrong is not the language but the rules: no list of them
exists. Many are only in a comment, in a test of the inside of the server, or in the
"Since then" of an ADR that corrects the decision above it. About one test in ten talks to
a server from the outside and can run against another implementation as it is.

## Decision

The server and the command line are ported to Rust, in this repository, on the branch
`rust`. It is merged into `main` once, when it can take the place of the Go server.

1. **The behaviour stays.** The routes, the answers and their codes, the gRPC services,
   the settings, the metrics, the keys and values in the store, and the output of the
   command line are those of v1.1.0. So is what is an accident of Go, as far as a client
   can see it. The exceptions are in point 5.
2. **A rule is accounted for before its Go code goes.** `port/matrix/` has a row for each
   Go file and each Go test, and says what has taken its place. Evidence that does not
   exist, or a test that Cargo does not run, fails the build (`port/matrix.py --check` and
   `--compiled`), and so does an open row of a unit that is marked as done. A unit is merged
   when it is done, and the branch when all are (`--complete`).
3. **Go stays the judge until the end.** The tests that talk to a server run against both
   servers. A generator sends the same operations to both and compares the answers and
   the state.
4. **The Go SDK stays in Go**: `pkg/producerclient`, `pkg/workerclient`,
   `pkg/adminclient`, `pkg/domain` and `pkg/api`. Its module path stays as well, so the
   releases go on with 1.x: a tag v2 would force another path on every user of the SDK.
5. **What changes:**
   - The data format is 4. A store or a backup of a Go server is refused, and nothing is
     converted ([0029](0029-a-release-stands-alone.md), [0033](0033-eben-stores-the-data.md)).
   - `pkg/server`, `pkg/config` and `pkg/auth` go. A Go program can no longer run the
     server in its own process, and a validator of tokens can no longer be compiled in:
     `jwks`, `static` and `multi` are left.
   - `goVersion` of `/version` and the label `go_version` have the version of Rust.
   - The metrics of the Go runtime, `go_*` and `codeq_memory_go_*`, go.
   - A message of an error may have other words where it quoted the JSON library of Go.
     Its code and its status stay.

## Consequences

- An installation starts empty. The Go server stays as it was next to the new one, and the
  way back is to point the clients to it again. Tasks that were created meanwhile have to
  be drained first.
- `main` takes no features while the port goes on. A correction there gets a row in the
  matrix, and is ported.
- Who embeds the server has to run it as a process of its own.

## Alternatives considered

- **Port behind the same interfaces, crate by crate, in one process.** Go and Rust would
  share the store, the locks and the leases through a C interface. That is the part that is
  hardest to get right, and it would be thrown away.
- **Only what the tests from the outside show.** They reach the minority of the rules.
- **A new design.** It would lose the one judge there is: the same question has to have the
  same answer in both servers.
