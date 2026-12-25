- What Raft logs is part of the log of the server. It goes to the standard output,
  follows `logLevel` and `logFormat`, and names the shard in `shard`; the messages
  begin with `raft:`. Until now these lines went to the standard error, in a format
  of their own and at the debug level. Change what looks for them there
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
