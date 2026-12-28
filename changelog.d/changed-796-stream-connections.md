- The two stream listeners have limits for a connection, without settings. The first
  message of a stream, `Hello`, has to come within 10 seconds, or the stream ends with
  `DEADLINE_EXCEEDED`. A connection has 10 seconds for its handshakes and at most 1000
  streams. When nothing has come from a client for 30 seconds the server sends a ping,
  and ends the connection when no answer comes within 10 seconds. gRPC libraries answer
  by themselves, so clients need no change
  ([limits](https://github.com/osvaldoandrade/codeq/blob/main/docs/limits.md#limits-without-a-setting),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
