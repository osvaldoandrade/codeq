- When a node handed a shard over after both other nodes had restarted, as in a rolling
  restart, the shard could be without a leader for one or two seconds. The node that was
  to lead asked for votes over connections from before the restarts, and got none. Each
  request of an election now has a new connection. Every release with Raft can do that
  ([#954](https://github.com/osvaldoandrade/codeq/issues/954)).
