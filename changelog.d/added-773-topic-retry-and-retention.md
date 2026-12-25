- A topic can set the backoff of its queue with `retry`:
  `{"policy", "baseSeconds", "maxSeconds"}`. It applies when a lease runs out
  and to a `nack` with `"backoff": true`, in place of `backoffPolicy`,
  `backoffBaseSeconds` and `backoffMaxSeconds` of the server
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- A topic can say how long its dead letters are kept with `dlqRetentionSeconds`
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- The policies of topics apply at cluster version 2, which a Raft cluster reaches
  by itself once every node runs v0.7.0. Below it the cluster treats them as
  v0.6.0 did, and a `PUT` with `retry` or `dlqRetentionSeconds` answers
  `503 feature_unavailable`
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
