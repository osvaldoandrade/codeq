- A node that was away for so long that the leader sends it a snapshot of a shard
  answers requests about the tasks of that shard with `503` `leader_unavailable`
  until it has all of it, and `GET /readyz` answers `503` too. Until now it answered
  from the store that was being filled: `404` for a task that exists, or a queue
  without its tasks
  ([#910](https://github.com/osvaldoandrade/codeq/issues/910)).
