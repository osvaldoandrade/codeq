- A Raft leader that got no CPU for longer than its lease took itself for the
  leader for a moment after it went on, although the others had elected another
  one: a container that is throttled, a frozen virtual machine, a process under
  `SIGSTOP`. A write was safe, because it could not commit. An answer that needs
  no commit came from a store that was behind: a create with the
  `deduplicationKey` of a task that had finished meanwhile was answered with that
  task, the replay of an `idempotencyKey` or a `taskId` showed the task as it was
  before, and a cancel, a result or a nack for a task the new leader had accepted
  was refused with `task_not_found`. Every release so far had this
  ([#884](https://github.com/osvaldoandrade/codeq/issues/884)).
- A leader now gives an answer below 500 to a write, other than `429` and the
  answer of a claim, only after a majority has confirmed that it leads, after the
  request came in. A node that is not confirmed forwards the request to the
  leader or answers `503 leader_unavailable`, which is safe to repeat: nothing
  was written. On the gRPC streams the ack has `leader_unavailable`. A batch
  answers it for the items that were not written and keeps the others
  ([#884](https://github.com/osvaldoandrade/codeq/issues/884)).
- A request that writes waits for nothing new. One that does not, a create that
  joins a waiting task for example, takes one round trip between the leader and
  a majority longer, and the requests that wait at the same time share it. The
  figures are in
  [Answers without a commit](https://github.com/osvaldoandrade/codeq/blob/main/docs/adr/0028-one-change-of-a-task-at-a-time.md#answers-without-a-commit)
  ([#884](https://github.com/osvaldoandrade/codeq/issues/884)).
- `codeq_leadership_rounds_total{result}` counts how often a leader asked a
  majority whether it still leads, and `codeq_leadership_waits_total` the
  answers that waited for it
  ([#884](https://github.com/osvaldoandrade/codeq/issues/884)).
