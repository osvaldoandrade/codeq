- `POST /v1/codeq/admin/queues/{command}/pause` and `/resume` hold back the
  tasks of a command and let them go on. While a queue is paused no claim and no
  stream gets a task of it; creates, schedules and delayed tasks go on, and a
  worker that holds a task can finish it. The pause lasts through restarts and
  changes of leader. It concerns the queue of the token's tenant only, needs no
  topic, and takes an optional `{"reason": "..."}`
  ([#774](https://github.com/osvaldoandrade/codeq/issues/774)).
- `GET /v1/codeq/admin/queues/{command}` has the new field `paused` and, for a
  paused queue, `pausedAt`, `pausedBy` and `pauseReason`
  ([#774](https://github.com/osvaldoandrade/codeq/issues/774)).
- `POST /v1/codeq/admin/queues/{command}/purge?state=ready|delayed|dlq&limit=N`
  deletes waiting tasks with their results and frees their deduplication keys. It
  answers `{"purged":n,"remaining":true|false}`: repeat it while `remaining` is
  true. The default limit is 100 and the largest 1000. A task a worker holds is
  never purged ([#774](https://github.com/osvaldoandrade/codeq/issues/774)).
- The three routes need the scope `codeq:queues:manage` or `codeq:admin`. In a
  Raft cluster they answer `503 feature_unavailable` until the cluster version
  is 2, which it reaches by itself once every node runs v0.7.0 or later
  ([#774](https://github.com/osvaldoandrade/codeq/issues/774)).
