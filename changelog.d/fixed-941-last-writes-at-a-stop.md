- A node with `fsyncOnCommit: false`, the default without Raft, no longer loses its last
  writes when it is stopped. A store that closes waits for its compaction, for seconds on
  a busy node, and what the node had acknowledged just before the stop was only in its
  memory until then. When Docker, Kubernetes or systemd killed it meanwhile, those writes
  were gone. The node now syncs all its stores before it closes the first one, and a
  second signal does not end that sync. If it fails, or has not ended two seconds after
  the grace period, the node ends with status 1 and the error
  `the last writes can be lost`
  ([#941](https://github.com/osvaldoandrade/codeq/issues/941)).
