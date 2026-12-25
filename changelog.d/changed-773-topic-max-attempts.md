- As announced in v0.6.0, a task that is created without `maxAttempts` gets the
  `maxAttempts` of the topic of its queue. It used to get `maxAttemptsDefault`,
  5, whatever the topic said. A create that names a value is not affected, and a
  task keeps the value it was created with, so the tasks that exist at the
  upgrade are not affected either
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
