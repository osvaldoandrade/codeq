- A task without a deadline is safe under an ID that a task with an absolute
  deadline (`expiresAt`) had before. It could be lost after its create was confirmed,
  if the create came in the very moment in which the server forgot the old ID, 48
  hours after it had removed the first task
  ([#925](https://github.com/osvaldoandrade/codeq/issues/925)).
