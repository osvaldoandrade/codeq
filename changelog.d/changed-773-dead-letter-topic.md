- As announced in v0.6.0, `deadLetterTopicRef` takes effect while the tenant
  has a topic with that name: each task that is dead-lettered then also becomes
  a new task of that topic, with the same payload, metadata and trace and a
  `deadLetter` block that says where it comes from. The original stays in its own
  dead-letter queue.
  Make sure that something consumes the queue of the dead-letter topic, or
  delete the topic. A topic with absolute expiry keeps its dead letters to
  itself
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- `deadLetterTopicRef` is optional now. Leave it out if the dead letters are to
  stay in their own queue only. A reference to a topic that does not exist is
  accepted and has no effect until it does, and one that leads back to the topic
  itself answers `422 validation_failed`
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- `codeq_dead_letter_routes_total{command,outcome}` counts the dead letters of
  the topics that name a dead-letter topic: `copied`, or in their own queue only
  because of `no_topic`, `circle` or `absolute_expiry`. The log warns of such a
  topic at most once an hour
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
