- `raft.peerDialAddrs` (`RAFT_PEER_DIAL_ADDRS`) makes a Raft voter dial its
  peers at other addresses than those in `raft.peers`. It is meant for
  fault-injection proxies between voters and is off by default
  ([#802](https://github.com/osvaldoandrade/codeq/issues/802)).
