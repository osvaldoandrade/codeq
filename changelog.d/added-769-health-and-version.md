- The server answers three probes without a token: `GET /livez` (`200`
  whenever the process serves HTTP), `GET /readyz` (`200` when the node can
  serve its role, `503` otherwise) and `GET /healthz` (the same answer as
  `/readyz`). A node is ready when every local Pebble shard answers a read
  and, in Raft mode, every local shard group knows a leader, so followers are
  ready too. The body names each check and its result. `GET /readyz/raft` is
  unchanged
  ([#769](https://github.com/osvaldoandrade/codeq/issues/769)).
- `GET /version` returns `{"version","commit","builtAt","goVersion"}` of the
  running server, and the metric
  `codeq_build_info{version,commit,go_version}` reports the same build.
  `codeq version` and `codeq --version` print the build of the CLI
  ([#769](https://github.com/osvaldoandrade/codeq/issues/769)).
- The Helm chart probes `/livez` for liveness and `/readyz` for readiness;
  before, it probed `/healthz`, which the server did not serve. If you write
  your own probes, use `/livez` for liveness: `/readyz` and `/healthz` answer
  `503` while a Raft node has no leader, and a restart does not give it one
  ([#769](https://github.com/osvaldoandrade/codeq/issues/769)).
- A program that embeds the server through the deprecated `pkg/app` and
  registers `/livez`, `/readyz`, `/healthz` or `/version` on its engine must
  remove its own route: the server now registers these paths, and
  registering a path twice panics at startup
  ([#769](https://github.com/osvaldoandrade/codeq/issues/769)).
