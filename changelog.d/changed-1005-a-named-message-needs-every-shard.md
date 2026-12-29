- On a server with several shards a message with a `messageId` of yours now needs one
  node that leads every shard, where it needed the first shard and those of its
  subscriptions: a task of an earlier publish can be on any of them. Until the nodes
  have brought the leaders together, which they do by themselves, the answer is
  `503 leader_unavailable` as before, and nothing is stored
  ([#1005](https://github.com/osvaldoandrade/codeq/issues/1005)).
- A publish answers `409 task_id_conflict` when more than 1,024 other task IDs on a
  shard begin with its `messageId` and a colon. Do not make the ID of one message the
  beginning of the IDs of thousands of others
  ([subscriptions](https://github.com/osvaldoandrade/codeq/blob/main/docs/subscriptions.md#repeating-a-publish),
  [#1005](https://github.com/osvaldoandrade/codeq/issues/1005)).
