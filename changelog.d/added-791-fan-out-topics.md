- A topic can have subscriptions, so that several consumers get every message. Each
  subscription is a queue of its own with the command `<topic>:<name>`, a policy and,
  if you want, a filter on the metadata of a message. Manage them under
  `/v1/codeq/admin/topics/{topic}/subscriptions`, with the scope
  `codeq:topics:manage`. `codeq:queues:read` is enough to read and to list them, in
  pages as the topics are listed. Workers claim their queues like any other, with a
  grant that names them ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- A subscription with waiting tasks is only deleted with `purge=true`, which deletes
  the tasks too. That needs the scope `codeq:queues:manage` as well, as the purge of a
  queue does. The audit trail has the changes of subscriptions under
  `subscription.upsert` and `subscription.delete`
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- `POST /v1/codeq/topics/{topic}/publish` stores a message as one task for each
  subscription whose filter accepts it. Repeating it with the same `messageId` stores
  nothing twice. `Publish` does the same on the stream `codeq.producer.v1`.
  `POST /v1/codeq/tasks` creates one task as before, whether the topic of that name has
  subscriptions or not ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- A message can have a `concurrencyKey`, which all of its tasks get. With
  `"ordered": true` in the policy of a subscription, its workers get the messages of a
  key one at a time and in the order in which you published them. A server with more
  than one shard refuses a message with a key
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- A publish can answer `503 publish_incomplete`, a new error code: some subscriptions
  have the message and others may not. Publish it again with the `messageId` of the
  answer, and the missing ones get it. This can only happen on a server with several
  shards, or to a message whose tasks have more than 16 MiB of payload together
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- In a cluster with several shards a message needs one node that leads the first shard
  and every shard that gets a task of it. The nodes see to that by themselves. If you
  have set `raft.keepLeadersTogether: false`, most messages are refused with
  `503 leader_unavailable`, so remove the setting before you publish to topics
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- The new metrics `codeq_topic_published_total{topic}` and
  `codeq_topic_fanout_tasks_total{topic}` count the messages and the tasks that they
  became ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- All of this needs
  [cluster version](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md#the-cluster-version)
  4. While a node of a cluster still runs a release before v0.9.0, these requests answer
  `503 feature_unavailable`. They turn on by themselves after the last node is upgraded
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
