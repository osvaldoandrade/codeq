- The server works on at most 1024 messages of a gRPC stream at a time, besides the
  open `Ready` requests, which `limits.maxReadyPerStream` bounds. So the memory that a
  stream takes is bounded. The server stops reading a stream when that many of its
  messages are unanswered, and goes on when it is done with one of them. The Go
  clients need no change. A client of your own has to read the answers while it sends,
  see
  [On the streams](https://github.com/osvaldoandrade/codeq/blob/main/docs/limits.md#on-the-streams)
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
- The messages of the gRPC streams take less CPU time on the server
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
