- The server forgets a queue that nobody claims from any more. Until now the name
  of every queue that a claim had asked for stayed in memory until a restart, also
  when the queue never had a task
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
