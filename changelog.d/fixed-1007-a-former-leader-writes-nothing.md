- A leader whose process had stood still, while the others elected another leader,
  could keep a write of its own that the cluster never agreed on, and its state
  differed from that of the others from then on
  ([#1007](https://github.com/osvaldoandrade/codeq/issues/1007)). hashicorp/raft
  handles a heartbeat beside its main loop. The heartbeat of the new leader gave the
  former one the new term before it knew that it led no more, the next write it was
  handed went into its log under that term, and the entry of the new leader at that
  place then passed for a copy of it. The first heartbeat of a term now goes through
  the main loop, where a leader ends before it writes another entry. It took a process
  that got no CPU for longer than an election, such as a container that is throttled or
  a virtual machine that is frozen, and a write that waited for it when it ran again.
  Every release with Raft had it.
- A node that kept such an entry does not repair itself. It shows in what only that
  node has: one ready task too many in what `GET /v1/codeq/admin/queues/{command}`
  answers there, for good, or a task that no other node returns. If one node of a
  cluster differs from the others in that way,
  [replace it](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#replace-a-node):
  remove it, start it empty and add it again
  ([#1007](https://github.com/osvaldoandrade/codeq/issues/1007)).
