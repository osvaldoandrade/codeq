- Every release publishes the Helm chart as
  `oci://ghcr.io/osvaldoandrade/charts/codeq`. It has the version of the release
  and installs its server, and it is one of the files that the release signs
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
- The Helm chart can install a Raft cluster: `replicaCount` 3 or 5, each node with
  a volume and an address of its own. `values-raft.yaml` in the chart is one to
  start from. An upgrade replaces one node after the other
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
- The Helm chart takes every setting of the server under `config`, and the tokens
  of the static provider and the other secrets under `secrets` or from a `Secret`
  of yours. It exposes the gRPC streams, gives a large store ten minutes to open
  (`startupTimeoutSeconds`), and has an optional `ServiceMonitor` and
  `NetworkPolicy`
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
