- A node that got a snapshot from the leader could fail to catch up. That happened when
  the answer to the first entries after the snapshot was lost: the node was killed, a
  connection broke, or the disk needed more than ten seconds. The node then loaded the
  same snapshot again and again, and was not ready until the leader had a newer one. No
  acknowledged task was lost. Every release with Raft can do that
  ([#955](https://github.com/osvaldoandrade/codeq/issues/955)).
