- A topic may have the name of any queue. The name of a topic had to be a DNS
  label, so the queue of a command with a dot, an underscore, a colon, an at sign
  or a plus, such as `cs.invoke`, or of one with more than 63 characters, ran
  with the defaults of the server and could have no `maxAttempts`, retry,
  dispatch limit, retention or dead-letter topic of its own. Now
  `PUT /v1/codeq/admin/topics/cs.invoke` stores its policy. The name is that of
  the command in lower case, of up to 136 characters. Two kinds of names are
  refused: `<topic>:<name>` with two labels, the queue of a subscription, which
  has its policy from the subscription, and a name that starts with the tenant
  and a dot. A topic whose name is no DNS label is the policy of its queue only:
  it has no subscriptions, cannot be a `deadLetterTopicRef`, and a publish to it
  answers `404 not_found`. Nothing changes for a topic whose name is a label, and
  nothing is stored differently
  ([the names of topics](https://github.com/osvaldoandrade/codeq/blob/main/README.md#queue-topic-administration),
  [ADR 0031](https://github.com/osvaldoandrade/codeq/blob/main/docs/adr/0031-a-topic-for-any-queue.md),
  [#1033](https://github.com/osvaldoandrade/codeq/issues/1033)).
