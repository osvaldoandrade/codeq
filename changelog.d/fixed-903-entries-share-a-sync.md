- A node of a cluster with `fsyncOnCommit: true` applies the entries of the Raft log
  that arrive together with one sync, up to 64 of them. Until now it synced each one,
  and a node that was away, or whose disk is slower than the others, caught up slowly
  or not at all. In a rolling upgrade from v0.7.0, where the new nodes sync and the
  old ones do not, writes could then stop for minutes when the next node went down
  ([#903](https://github.com/osvaldoandrade/codeq/issues/903)).
