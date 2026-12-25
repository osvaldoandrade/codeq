- Every Pebble store in a data directory carries a marker: the format of the
  data, the number of shards, which shard the store is, and the cluster it
  belongs to. The server checks it at every start and refuses a directory
  that does not fit its configuration, instead of serving some of the tasks.
  A directory written by an earlier release is adopted by the first start,
  with the line `data directory adopted` in the log
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
- A node whose data directory belongs to one Raft cluster refuses to join
  another, for example after a volume was attached to the wrong node
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
