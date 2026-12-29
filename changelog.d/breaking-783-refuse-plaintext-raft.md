- A server whose Raft port listens without TLS on an address that other machines can
  reach does not start, as v0.8.0 announced. Such an address is a wildcard like
  `:7000`, the address of an interface, or a name other than `localhost`. The server
  ends with status 1 before it opens its data directory, and says which address it
  is:

  ```
  [ERROR] invalid configuration:
  [ERROR] raft.allowInsecure is not true, and Raft would listen without TLS at raft.bindAddr ":7000", which is off loopback: nothing encrypts what it replicates there, and nothing identifies a peer. Give the nodes certificates (tls.raft, see docs/security/transport.md), or set raft.allowInsecure: true where something else protects the port
  ```

  A server without Raft is not concerned. Neither is a node whose `raft.bindAddr` is
  on loopback, or whose `tls.raft.mode` is `permissive` or `strict`. To see before the
  upgrade whether a node is concerned, look for `codeq_raft_plaintext` in its log:
  v0.8.0 writes that warning at every start of such a node. Or run
  `codeq-server --validate` of v0.9.0 with the configuration of the node. It prints
  the second line above and exits with status 1, and starts nothing.

  Then do one of these on every node before you upgrade. v0.8.0 knows both:
  - give the nodes certificates
    ([how, in a cluster that runs](https://github.com/osvaldoandrade/codeq/blob/main/docs/security/transport.md#move-a-running-cluster-to-tls));
  - or, if something else protects the port, such as a service mesh or a network of
    its own, set `raft.allowInsecure: true` (`RAFT_ALLOW_INSECURE=true`), which says
    that plaintext is meant.

  A Go program gets the error from `config.Config.Validate`, as a `*config.ValueError`
  with the key `raft.allowInsecure`
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- In a rolling upgrade of a cluster that has neither certificates nor the setting, the
  first node that gets v0.9.0 does not start: it ends at once with the error above,
  and whatever starts it again gets the same. The nodes that still run v0.8.0 go on. A
  cluster of three keeps its majority and serves with two nodes, and nothing was
  written to the data directory of the third. Give that node the setting or the
  certificates and start it again, or start v0.8.0 on it again; then change the other
  nodes before you go on
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- The Helm chart refuses to install or upgrade a cluster (`replicaCount` 3 or 5) whose
  values have neither `tls.raft.mode` nor `config.raft.allowInsecure: true`. Its nodes
  listen on port 7000 of their pods, which every pod can reach. `helm upgrade` fails
  with a message that names both values, and changes nothing, so a cluster that was
  installed with the chart of v0.8.0 goes on as it is. Add one of the two to your
  values and upgrade again;
  [TLS in the README of the chart](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#tls)
  has both. The chart sees neither `RAFT_ALLOW_INSECURE` nor `TLS_RAFT_MODE` in
  `extraEnv`: put them into the values. A release that keeps the chart of v0.8.0 and
  only changes `image.tag` has no such check: its first new pod stays in
  `CrashLoopBackOff`, with the error in its log, while the others serve.
  `values-raft.yaml` and the values that `codeq install` writes for the sizes `medium`
  and `large` now set `config.raft.allowInsecure: true`, with a comment that says what
  has to protect the port then. A single node is not concerned
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- The server no longer logs `codeq_raft_plaintext`. Whatever watched the log for it has
  nothing to find in v0.9.0
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
