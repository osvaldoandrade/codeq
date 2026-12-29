- A publish that is repeated knows its message whatever has become of the
  subscriptions. In v0.9.0 the answer to a repeat lacked the task of a subscription
  that was deleted since, and when every subscription that got the message was
  deleted, the repeat was a new message: it was answered with no task, or stored
  again for subscriptions that had come after the first publish. Now the server
  finds the tasks of a message by their IDs. Nothing is stored differently, so the
  repair takes effect as soon as a node with it leads
  ([#1005](https://github.com/osvaldoandrade/codeq/issues/1005)).
