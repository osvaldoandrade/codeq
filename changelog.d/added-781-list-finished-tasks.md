- `GET /v1/codeq/admin/queues/{command}/tasks` accepts `state=completed`,
  `failed` and `cancelled`, and lists the tasks that finished with that status,
  the last ones first, with the paging and the `metadata` filter of the other
  states. `failed` lists every failed task, so it shows the tasks of `dlq` in the
  order they failed. A page can hold fewer tasks than `limit`, or none, and still
  have a `nextCursor`: go on until there is none
  ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
- The three states need cluster version 2, which a Raft cluster reaches by itself
  once every node runs v0.7.0, and answer `503 feature_unavailable` below it.
  Tasks that finished before that are not listed; you can still read, requeue
  and delete them by their ID. A completed task of a topic with absolute expiry
  is not listed either, because it leaves nothing behind
  ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
- A finished task has the new field `finishedAt`
  ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
- Each finished task takes one more entry in the store until retention removes
  it. Together with the attempt log that is about 300 bytes for a task that
  finishes on its first attempt
  ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
