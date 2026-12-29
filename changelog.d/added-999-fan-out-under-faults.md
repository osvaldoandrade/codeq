- The fault-injection scenarios publish to topics with subscriptions now, while
  nodes are killed, paused and cut off, and two new scenarios take the leader away
  while messages are published and subscriptions change, with one shard and with
  three. The checker holds a publish to what
  [subscriptions](https://github.com/osvaldoandrade/codeq/blob/main/docs/subscriptions.md)
  promise: one task for each subscription on every node, the first answer again for
  a repeat, and nothing for a subscription that came later.
  [Resilience](https://github.com/osvaldoandrade/codeq/blob/main/docs/resilience.md#messages-to-topics)
  describes the new invariant and names what is still not covered
  ([#999](https://github.com/osvaldoandrade/codeq/issues/999)).
