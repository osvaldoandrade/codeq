- A server with several shards that syncs every write raises `GOMAXPROCS`, the number
  of threads that run Go code, to one more than it has shards when it has at least as
  many shards as processors. Until now all threads could wait for the disk at once,
  and the server stood still although its processors were idle: with 8 shards on 4
  processors a cluster did 920 tasks per second over HTTP in a benchmark, and does
  1,310 now. A server with a CPU limit below its number of processors keeps the value
  of Go, and so does one with `GOMAXPROCS` in its environment. The log says at the
  start which value it has and why (event `codeq_gomaxprocs`), and with a CPU limit
  which one to try
  ([figures](https://github.com/osvaldoandrade/codeq/blob/main/docs/performance.md#several-shards),
  [#880](https://github.com/osvaldoandrade/codeq/issues/880)).
