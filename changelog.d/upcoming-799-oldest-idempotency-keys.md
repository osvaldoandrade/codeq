- v1.0.0 no longer finds a task by an idempotency key that v0.5.15 or an older release
  has stored. A create that repeats such a key makes a new task then. This matters only
  if a task from that time is still in the store, because a key lasts as long as its
  task
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
