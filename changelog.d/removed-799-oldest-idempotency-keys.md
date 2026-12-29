- The server no longer finds a task by an idempotency key that v0.5.15 or an older release
  has stored: a create that repeats such a key makes a new task. This concerns you only if
  tasks from before your upgrade to v0.6.0 are still in the store, which you see by their
  `createdAt`, and a producer still repeats their creates. A key goes with its task, and a
  finished task goes after 24 hours or the `retentionSeconds` of its topic. So these are
  tasks that still wait, and dead letters. Let them finish or delete them before you
  upgrade. Keys that v0.6.0 or a later release has stored work as before
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
