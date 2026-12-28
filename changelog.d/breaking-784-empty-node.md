- A Raft node that starts with an empty data directory takes no part in a cluster that
  was there before, until it is removed and added with `codeq cluster remove` and
  `codeq cluster add`. Until then it answers `503`, does not vote and confirms no
  writes, like a node that is down. v0.7.0 let it take its old place, although it had
  forgotten which writes it had confirmed, and an acknowledged write could be lost. If a
  script of yours replaces nodes or empties their volumes, add the two commands to it
  ([Replace a node](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#replace-a-node),
  [#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- The first start of a new cluster needs every node that is named in
  `raft.peerHTTPAddrs`. Until now a majority was enough. If you write your own manifests
  for Kubernetes, set `podManagementPolicy: Parallel` in the StatefulSet and
  `publishNotReadyAddresses: true` in its headless Service, because no node is ready
  before it has reached the others
  ([Start a new cluster](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#start-a-new-cluster),
  [#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- Set `raft.peerHTTPAddrs` on every node of a cluster. An empty node without it has
  nobody to ask, takes part at once as before, and logs a warning
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- `codeq cluster` works from cluster version 3 on. When a node loses its data while you
  upgrade from v0.7, start it empty with the new release, finish the upgrade on the other
  nodes, and then remove it and add it
  ([the steps](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md#a-node-that-loses-its-data-during-the-upgrade),
  [#784](https://github.com/osvaldoandrade/codeq/issues/784)).
