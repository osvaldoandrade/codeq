- From v0.9.0 a server whose Raft port listens off loopback without TLS refuses to
  start. This release logs a warning at every start (`codeq_raft_plaintext`). Give
  the nodes certificates before you upgrade
  ([how](https://github.com/osvaldoandrade/codeq/blob/main/docs/security/transport.md#move-a-running-cluster-to-tls)),
  or set `raft.allowInsecure: true` (`RAFT_ALLOW_INSECURE`, in the Helm chart
  `config.raft.allowInsecure`) if something else protects the port, such as a service
  mesh or a network of its own. Nothing changes for a server without Raft
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
