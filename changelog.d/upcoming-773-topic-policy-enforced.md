- From v0.7.0 the policy of a topic is applied to the tasks of its queue. Today
  only the fields of absolute expiry are; the others are stored and have no
  effect. The server logs one warning at startup for each topic whose tasks
  will be treated differently (`event=codeq_upcoming_topic_policy`, with the
  tenant, the topic and the fields). Look at each of them before you upgrade
  to v0.7.0 and correct the values that were never meant to apply
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)):
  - `maxAttempts` becomes the default of a task created without its own.
  - `priorityTiers` are the priorities a task may have, within 0 to 9. A create
    with another priority answers `400`. A stored 10 is read as 9.
  - `deadLetterTopicRef` takes effect while the topic it names exists: each
    task that is dead-lettered then also becomes a new task of that queue, and
    the original stays where it is. Make sure something consumes that queue.
    A topic with `absoluteExpiry` is left out, because the copy would outlive
    the task.
  - `retentionSeconds` is how long a finished task and its result are kept,
    counted from the moment it finished. Without it they are kept for 24 hours.
    Dead-lettered tasks have a setting of their own, `dlqRetentionSeconds`.
  - `maxConsumers` is the most tasks of the queue in progress at once.
- From v0.7.0 a dead-lettered task is kept for 14 days, where it is kept for
  about one day today. This holds for every queue, with a topic or without, and
  the new policy field `dlqRetentionSeconds` changes it. Plan for the disk space
  if many of your tasks are dead-lettered
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
