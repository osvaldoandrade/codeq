- As announced in v0.6.0, a finished task and its result are kept for the
  `retentionSeconds` of the topic, or for 24 hours without one, counted from the
  moment the task finished. It used to be 24 hours from its creation in most
  cases, so a task that had waited for 23 hours lost its result an hour after it
  completed
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- As announced in v0.6.0, dead-lettered tasks are kept for 14 days, or for the
  new `dlqRetentionSeconds` of the topic. It was about a day. Expect the
  dead-letter queues, and an alert on their size, to grow for two weeks after the
  upgrade
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- Tasks that finished before the upgrade go by the old rule, and topics with
  absolute expiry do not change
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
