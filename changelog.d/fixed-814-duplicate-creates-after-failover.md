- After a leader change, a create repeated with the same `taskId` or
  `idempotencyKey` returns the task that was already acknowledged, and a
  schedule slot that has fired does not fire again. A node that had just won
  the election decided from a store that did not hold its predecessor's last
  writes yet, and made the task a second time. Results, nacks, dead-letter
  requeues, retention cleanup and updates of topics, schedules and
  subscriptions had the same gap and could be refused or applied to an old
  copy. There is nothing to do
  ([#814](https://github.com/osvaldoandrade/codeq/issues/814)).
- A write that reaches a new leader waits until that node has applied what the
  previous leader committed. If the node cannot catch up, HTTP writes get
  `503 leader_unavailable` with `Retry-After`: nothing was read or written, so
  the client can repeat the request
  ([#814](https://github.com/osvaldoandrade/codeq/issues/814)).
- A follower no longer answers a repeated create with an `idempotencyKey` from
  its own copy. HTTP clients see no difference, because the follower forwards
  the create to the leader. On the gRPC producer stream such a create now gets
  the not-leader error every other create sent to a follower already gets
  ([#814](https://github.com/osvaldoandrade/codeq/issues/814)).
