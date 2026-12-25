- Tasks of a queue can share a `concurrencyKey`, for example the customer they
  work for. At most `concurrencyLimit` of them (1 to 10000) are in progress at
  once. Without that field the new `maxInFlightPerKey` in the policy of the topic
  applies, and without either a key runs one task at a time. The other tasks of the
  key wait, the tasks of other keys do not, and no worker has to give a task back.
  Set the fields on a create, per item of a batch, on the producer stream, in the Go
  producer client or with `codeq task create --concurrency-key`. Every claim and
  `GET /tasks/{id}` return them
  ([#777](https://github.com/osvaldoandrade/codeq/issues/777)).
- `"ordered": true` in the policy of a topic delivers the tasks of a
  `concurrencyKey` one at a time and in the order of their creation. A task that is
  given back, or whose lease runs out, comes before the ones behind it, also while
  it waits for its delay. Such a topic may name only one priority. To give tasks an
  order, wait for the answer to each create or send them in one batch
  ([#777](https://github.com/osvaldoandrade/codeq/issues/777)).
- An `idempotencyKey` or a `deduplicationKey` next to a `concurrencyKey` counts
  among the tasks with that key. `taskId` together with a `concurrencyKey` is refused
  on a server with more than one shard
  ([#777](https://github.com/osvaldoandrade/codeq/issues/777)).
- `GET /v1/codeq/admin/queues/{command}` adds `parked`, the ready tasks that wait
  for their key, and `held`, the delayed ones that hold it. The new metric
  `codeq_dispatch_parked{command}` reports the first
  ([#777](https://github.com/osvaldoandrade/codeq/issues/777)).
- A Raft cluster takes these fields from cluster version 2 on, which it reaches once
  every node runs v0.7.0 or later. Until then a create with a `concurrencyKey` and a
  topic with `maxInFlightPerKey` or `ordered` are refused with `503`
  `feature_unavailable`
  ([#777](https://github.com/osvaldoandrade/codeq/issues/777)).
