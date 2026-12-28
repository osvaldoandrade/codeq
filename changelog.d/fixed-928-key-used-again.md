- An `idempotencyKey` can be used again when its task had a deadline (`expiresAt`) and
  is over. If a create without a deadline did so in the very moment in which the server
  removed the old task, the server forgot the key, and the next create with it made a
  second task. Every release since v0.5.6, the first one with deadlines, can do that
  ([#928](https://github.com/osvaldoandrade/codeq/issues/928)).
