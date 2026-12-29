- A client of the gRPC streams can send pings (keepalive of HTTP/2) to notice that the
  network to its node is gone: one in 5 seconds at most, while it has a stream. Before,
  the server ended the connection of a client that sent more than one in 5 minutes. The Go
  clients send them by themselves
  ([limits](https://github.com/osvaldoandrade/codeq/blob/main/docs/limits.md#limits-without-a-setting),
  [#795](https://github.com/osvaldoandrade/codeq/issues/795)).
