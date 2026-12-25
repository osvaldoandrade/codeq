- `POST /v1/codeq/admin/tasks/cleanup` sent to a Raft follower is forwarded to
  the leader, like every other write. Before, a follower answered `500` with
  one shard, and `200` without removing anything with several
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
