- A server that stops no longer ends in a panic (`pebble: closed`) when a
  schedule is due, or expired subscriptions are being removed, at that moment. It
  waits for its background work before it closes its stores
  ([#786](https://github.com/osvaldoandrade/codeq/issues/786)).
