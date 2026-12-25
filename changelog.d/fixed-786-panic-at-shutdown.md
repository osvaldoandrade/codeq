- A server that stops no longer ends in a panic (`pebble: closed`) while it is at
  work: with workers connected over gRPC, when a schedule is due, or when expired
  subscriptions are being removed. It finishes what is in progress before it
  closes its stores. On a single node without `fsyncOnCommit`, the panic could
  lose the last writes the server had acknowledged. Stop the workers of such a
  node before you stop it for this upgrade
  ([#786](https://github.com/osvaldoandrade/codeq/issues/786)).
