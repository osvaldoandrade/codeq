- The retention sweep and `POST /admin/tasks/cleanup` remove the dead-letter
  entry of a task together with the task. They left it behind, so the `dlq`
  count of a queue kept growing with tasks that no longer existed, and an alert
  on it fired for them. Entries that an older release left behind go with the
  next bulk requeue of that queue
  ([#744](https://github.com/osvaldoandrade/codeq/issues/744)).
