- A claim whose worker went away before the answer was sent is taken back: the
  task can be claimed again at once and the lost delivery counts as a deferral,
  not against `maxAttempts`. Until now the task stayed `IN_PROGRESS` until its
  lease ended. This covers `/tasks/claim`, long polls included, every task of
  `/tasks/claim/batch`, and both kinds of assignment on the worker stream. It is
  best effort: an answer lost after the server sent it still waits for the
  lease ([#765](https://github.com/osvaldoandrade/codeq/issues/765)).
- A batch claim on the worker stream delivers the tasks it has when one storage
  shard fails. They were leased, and the stream answered only the error
  ([#765](https://github.com/osvaldoandrade/codeq/issues/765)).
