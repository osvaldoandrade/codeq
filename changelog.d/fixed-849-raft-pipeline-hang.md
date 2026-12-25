- A Raft leader keeps sending entries to a follower that refused some, answered
  too late or knew a newer term. When such an answer came at a bad moment, the
  follower got heartbeats but no more entries until the leader changed. The
  cluster then had one copy less than it seemed to have, with three nodes the
  loss of the other follower stopped it, and the leader hung when it was stopped
  ([#849](https://github.com/osvaldoandrade/codeq/issues/849)).
