- `POST /v1/codeq/tasks/batch`, and a `CreateTaskBatch` on the producer stream, write
  their tasks at once, with one commit for each shard. Until now every task had a
  commit of its own and waited for the one before it, which takes long when the server
  syncs every write, as a cluster now does by default. Where a create took 39 ms, a
  batch of 50 took 1,758 ms and takes 37 ms now
  ([#934](https://github.com/osvaldoandrade/codeq/issues/934)).
- The tasks of a batch create that were in the same commit share its fate: when the
  outcome is not known, all of them have the error `outcome_unknown`, where only one
  had it before. As before, send such a task again only with the same `taskId` or
  `idempotencyKey`
  ([#934](https://github.com/osvaldoandrade/codeq/issues/934)).
