- `attempts` counts deliveries. It is incremented once, when a task is
  claimed; a nack and an expired lease no longer add to it. `maxAttempts: N`
  now gives a task N deliveries, and `attempts` on a claimed task is the
  number of the delivery in hand. Before, a task that failed on every run was
  dead-lettered after about half as many runs: the default of 5 gave 3, and
  `maxAttempts: 2` gave no retry. If you doubled `maxAttempts` to compensate,
  halve it when you upgrade, and change a client that reads `attempts` as two
  per delivery. A task in progress during the upgrade keeps the attempts it
  has. In a Raft cluster the leader counts, so during a rolling upgrade the
  count follows the build that leads
  ([#740](https://github.com/osvaldoandrade/codeq/issues/740)).
