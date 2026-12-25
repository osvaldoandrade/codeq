- A server that stops no longer ends in a panic (`pebble: closed`) while it is at
  work: with producers or workers connected over gRPC, when a schedule is due,
  when expired subscriptions are being removed, or when a new Raft leader makes
  itself known at that moment. It finishes what is in progress before it closes
  its stores. On a single node without `fsyncOnCommit`, the panic could lose the
  last writes the server had acknowledged. Before you stop such a node for this
  upgrade, stop the producers and workers that are connected to it over gRPC
  ([#786](https://github.com/osvaldoandrade/codeq/issues/786)).
