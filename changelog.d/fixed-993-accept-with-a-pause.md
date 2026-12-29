- With `raft.muxEnabled`, a node that had too many files open tried to accept the
  connections of other nodes without a pause. That occupied a processor and wrote hundreds
  of thousands of lines a second into the log. The node waits between two tries now, up to a
  second, and writes one line for all of them
  ([#993](https://github.com/osvaldoandrade/codeq/issues/993)).
