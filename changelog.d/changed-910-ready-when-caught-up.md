- After a start, `GET /readyz` of a node in a cluster answers `503` until its store has
  what the leader has, but for the last 1,000 entries of the log. Until now it answered
  `200` as soon as the node knew the leader, and a rolling upgrade that went on then
  could stop all writes until the node had caught up. The answer has a new check
  `replication` whose `reason` names the shard and the distance, and the log says it
  once a minute (event `codeq_catching_up`). There is no time limit
  ([what to do when a node does not catch up](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md#when-a-new-node-does-not-catch-up),
  [#910](https://github.com/osvaldoandrade/codeq/issues/910)).
