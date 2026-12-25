- From v0.6.0 `attempts` counts deliveries. It is incremented once, when a
  task is claimed; a nack and an expired lease no longer add to it, so
  `maxAttempts: N` gives a task N deliveries. Today a task that fails on
  every run is dead-lettered after about half of that: the default of 5
  gives 3 runs, and `maxAttempts: 2` gives no retry. If you doubled
  `maxAttempts` to compensate, halve it when you upgrade, not before. A
  client that reads `attempts` as two per delivery needs the same change
  ([#740](https://github.com/osvaldoandrade/codeq/issues/740)).
