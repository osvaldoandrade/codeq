- In a cluster with several shards one node leads all of them again within about 8
  seconds after the leader has failed, not 15. Until then a claim misses the tasks of some
  shards, and most messages to topics are refused
  ([#882](https://github.com/osvaldoandrade/codeq/issues/882)).
