- A task can carry `metadata`, a map of strings next to its payload, for example
  `{"owner": "billing"}`. Set it on a create, per item of a batch, on the
  producer stream (`CreateTask.metadata`) or in the Go producer client.
  `GET /tasks/{id}`, every claim, the admin listings and the worker stream
  (`Task.metadata`) return it, and it stays with the task across retries,
  deferrals and a requeue from the dead-letter queue. A task has at most 16
  entries, with keys of 1 to 64 characters from `[A-Za-z0-9._:@+-]` and values of
  at most 256 bytes. Keys that start with `codeq.` are reserved for the server.
  Any other create answers `400 invalid_request`
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
- `GET /v1/codeq/admin/queues/{command}/tasks` accepts `metadata.<key>=<value>`,
  once for each key, and lists the tasks that match all of them. There is no
  index for it: a request reads at most 5,000 tasks and keeps those that match,
  so a page can hold fewer tasks than `limit`, or none, and still have a
  `nextCursor`. Follow the cursor until it is absent
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
- During a rolling upgrade of a Raft cluster, start to send `metadata` once every
  node runs v0.7.0. An older node that leads ignores the field, and a task that
  it changes loses the metadata it had. Nothing else of the task is lost
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
