- From v0.8.0 a Raft node that starts with an empty data directory takes no part
  in a cluster that has been formed before until an operator adds it, with the new
  commands `codeq cluster remove` and `codeq cluster add`. Until then it answers
  `503`, does not vote and confirms no writes, like a node that is down. Today it
  takes its old place by itself. It then votes although it has forgotten which
  writes it had confirmed, and an acknowledged write can be lost when the leader
  fails at that moment. If you replace nodes or empty their volumes with a script,
  add the two commands to it when you upgrade. Until then follow
  [the steps for an empty data directory](https://github.com/osvaldoandrade/codeq/blob/main/docs/storage-safety.md#a-node-that-starts-with-an-empty-data-directory).
  A node with `raft.bootstrap` forms a new cluster only once each of its peers has
  answered that its data directory is empty too, so start all nodes of a new cluster.
  Nothing changes for a server without Raft and for nodes that keep their data
  directory
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
