- A node of a cluster that applies its log again after a start no longer answers reads
  from the past ([#992](https://github.com/osvaldoandrade/codeq/issues/992)). Its store
  goes through older states then, so a task that the node had shown as finished could
  wait again there, or be missing. The node now answers `503` `leader_unavailable` until
  it has everything that it had, and `GET /readyz` says `applying its log again`. Writes
  and claims were never affected, because they go to the leader. A node does this
  [after an upgrade from a release before v0.6.0 and in a few other
  cases](https://github.com/osvaldoandrade/codeq/blob/main/docs/storage-safety.md#restart-of-a-raft-voter).
  One of them has become rare: a process that was killed while it started.
