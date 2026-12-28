- Creates with a task ID, an idempotency key or a deduplication key no longer wait for
  each other's commits. All of them shared 32 locks, so at most 32 could share a sync or
  a round of Raft, however many clients there were. With 256 clients and
  `fsyncOnCommit`, which is on in a Raft cluster now, a cluster of three nodes took 180
  creates per second with an ID and 820 without; it takes 960 with one now
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
