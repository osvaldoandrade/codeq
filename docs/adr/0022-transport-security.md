# ADR 0022: Transport security on every listener

- **Status**: Accepted
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: [roadmap to 1.0](../roadmap-1.0.md) item O1

Code references are to `main` at `095589c`.

## Context

No listener of the server can speak TLS.

- The HTTP API is served with `ListenAndServe` (`cmd/server/main.go:67`).
- Both gRPC streams are created with `grpc.NewServer()` and no credentials
  (`internal/bootstrap/server/worker_stream.go:57`,
  `producer_stream.go:41`). The first message of a stream carries the
  bearer token.
- The Raft transport is plain TCP. With the mux, a connection is routed by
  reading four bytes that name the group
  (`internal/raft/mux_transport.go:153-174`); nothing identifies the peer.

A deployment behind a proxy or a service mesh gets encryption from it. A
Docker Compose or bare-metal install gets none, and inside a mesh the Raft
port accepts any workload the mesh lets through. The Go clients default to
insecure credentials unless the caller passes dial options.

The server already makes TLS connections outward: leader forwarding to
`https://` peers with a minimum of TLS 1.2
(`internal/leaderforward/forwarder.go:165`) and the OTLP exporter.

## Decision

**Each listener has a TLS block.** `tls.http`, `tls.workerStream`,
`tls.producerStream` and `tls.raft` each take:

```yaml
certFile: /etc/codeq/tls/tls.crt
keyFile: /etc/codeq/tls/tls.key
clientCAFile: /etc/codeq/tls/ca.crt   # optional
clientAuth: none | request | require
minVersion: "1.2" | "1.3"             # default 1.2
```

A `tls.default` block applies to a listener without its own. A listener
with no block stays plaintext, so terminating TLS in a proxy or mesh
remains a supported deployment.

**Raft uses mutual TLS.** With `tls.raft` set, both ends of a Raft
connection present a certificate that chains to `clientCAFile`. The
transport wraps the existing stream layer: the acceptor hands TLS
connections to the mux and the dialer uses TLS, so the group prefix
travels inside the encrypted stream. A
[note of 2026-12-28](#open-questions-settled) says what else that
certificate needs.

**A live cluster can be switched without downtime.** A plaintext node and
a TLS node cannot talk, so `tls.raft.mode` has three values:

| Mode | Accepts | Dials |
|---|---|---|
| `off` (default) | plaintext | plaintext |
| `permissive` | both | TLS if `dialTLS: true`, else plaintext |
| `strict` | TLS | TLS |

The acceptor tells the two apart by the first byte: a TLS handshake starts
with `0x16`, and a group prefix starts with `0x00`. The switch is three
rolling restarts: `permissive`, then `permissive` with `dialTLS: true`,
then `strict`.

**Certificates are reloaded without a restart.** The server rereads the
files when they change, so a rotation by cert-manager or a similar tool
needs no restart.

**Plaintext Raft off loopback becomes an explicit choice.** The release
that adds TLS warns at startup when Raft listens off loopback without it.
The following release refuses to start in that case unless
`raft.allowInsecure: true` is set.

**Leader forwarding trusts the cluster CA.** `raft.peerHTTPAddrs` may
already hold `https://` URLs; the forwarder gains a CA file and, when the
HTTP listener requires client certificates, presents the node's own.

**Clients.** The Go clients gain `TLS *tls.Config` and an explicit
`Insecure` flag in their `Config`, and stop defaulting to insecure
credentials silently. The CLI gains `--ca-cert` and `--insecure`. The Helm
chart mounts the secrets and can request them from cert-manager.

## Consequences

- An install without a proxy can protect tokens and task payloads in
  transit, and a Raft node accepts replication only from holders of a
  cluster certificate.
- Operators provision and rotate certificates. The reload removes the
  restart, not the provisioning.
- Replication gains TLS overhead. The Raft benchmarks
  (`internal/bootstrap/server/raft_grpc_bench_test.go`) are run with and
  without it and the difference is published.
- Clusters that keep plaintext Raft off loopback must set
  `raft.allowInsecure` after two releases. It is announced one release
  ahead (ADR 0017).

## Alternatives considered

- **Rely on a service mesh**: unavailable to Compose and bare-metal
  installs, and it leaves the choice of who may speak Raft to mesh policy.
- **A shared-secret handshake on the Raft port**: it authenticates and does
  not encrypt, and it adds a secret format of its own.
- **Network policy or a private overlay**: useful, outside codeQ, and not a
  default anyone gets.
- **TLS everywhere with no plaintext mode**: breaks every deployment that
  terminates TLS upstream.

## Open questions, settled

Settled on 2026-12-25, when the roadmap was started. They hold unless a later
ADR changes them.

1. Should a Raft peer certificate be pinned to its peer ID through a
   subject alternative name, or is chaining to the cluster CA enough?

   *Answer*: Chaining to the cluster CA is enough. The CA is the statement
   of who belongs to the cluster.

   *Note of 2026-12-28*: The certificate of a peer also has to be good for a
   server and for a client. When one `tls.default` is for every listener, the
   CA of the cluster also signs the certificates of the clients of the API,
   and each of those clients could have been a peer. The rule costs no node
   anything: a node is at both ends of its connections, so its certificate
   needs both uses anyway. A certificate that lists no use at all is good for
   any, so a CA that signs for the nodes only is still the better protection.
   Names are not compared, as decided.

2. Should `minVersion` default to 1.3 for Raft, where both ends are
   codeQ?

   *Answer*: 1.2 on every listener, configurable. One default is easier to
   reason about, and both versions are sound.

3. Is refusing plaintext Raft off loopback, after one release of warning,
   too strict for existing clusters?

   *Answer*: No. The release that adds TLS warns, the next one refuses to
   start without `raft.allowInsecure: true`, and that setting is one line.

## References

- ADR 0011 (each voter advertises its own peer address).
- ADR 0023 (cluster operations), ADR 0017 (announcing incompatible
  changes).
