- When a write panics, which ends one request and not the server, everything that the
  request had taken is free again. A lock stayed taken before: after the next change of
  the leader, no write of the shard went through until the node was started again. Tasks
  that the request had in hand could not be claimed until then either. No such panic is
  known ([#960](https://github.com/osvaldoandrade/codeq/issues/960)).
