- A task has the new field `attemptLog` with its last ten attempts: the worker,
  when it claimed the task, when and how the attempt ended, and the error. The
  outcomes are `completed`, `failed`, `nack`, `deferred`, `abandoned`,
  `lease_expired` and `cancelled`. `GET /v1/codeq/tasks/{id}` and the listings
  return it, and a requeue from the dead-letter queue keeps it. A claim does not
  return it, so what a worker receives stays small. The reason of a `defer`,
  which only the debug log had, is in it too
  ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
- A task in progress has the new field `claimedAt`, also in the answer to a
  claim ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
- The log starts at cluster version 2, which a Raft cluster reaches by itself
  once every node runs v0.7.0. The attempts before that are not in it
  ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
