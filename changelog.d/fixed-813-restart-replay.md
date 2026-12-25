- A restarted Raft voter continues from what its store holds instead of
  applying its log again. Its reads no longer go back in time, and when it is
  elected it serves writes as soon as it has applied what it missed, not after
  a replay that grew with the log
  ([#813](https://github.com/osvaldoandrade/codeq/issues/813)).
- The first start after the upgrade still applies the log once, because
  releases before v0.6.0 do not record how far a store is. Going back to one of
  them works as before: when this release starts again it sees that another one
  has opened the store, and applies the log once more. The server log names
  what a start did (`codeq_raft_resumed` or `codeq_raft_replay`) and
  [storage safety](https://github.com/osvaldoandrade/codeq/blob/main/docs/storage-safety.md#restart-of-a-raft-voter)
  describes it
  ([#813](https://github.com/osvaldoandrade/codeq/issues/813)).
