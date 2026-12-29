- A node that does not lead keeps its connections to the leader. Until now it kept 32,
  and with more requests than that at once it opened a connection for most of those it
  passed on, and closed it again. Under load it could run out of ports that way, and
  then answered `503 leader_unavailable`
  ([#963](https://github.com/osvaldoandrade/codeq/issues/963)).
