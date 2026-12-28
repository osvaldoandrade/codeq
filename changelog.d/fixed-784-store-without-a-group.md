- A server that ran without Raft and is started again as a node of a new cluster gives
  the cluster its [cluster version](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md#the-cluster-version),
  also when it was started twice before the cluster had a leader. Since v0.7.0 it took
  its own version for the one of the cluster then, and the other nodes stayed at
  version 0 ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
