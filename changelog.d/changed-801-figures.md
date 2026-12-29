- The throughput in the
  [README](https://github.com/osvaldoandrade/codeq/blob/main/README.md#deployment-modes-and-measured-throughput)
  and in
  [Performance](https://github.com/osvaldoandrade/codeq/blob/main/docs/performance.md#a-cluster-with-and-without-the-syncs)
  is that of v0.9.0, measured again on runners with three kinds of processors. The
  figures 76,639, "9-10k", 83k and 23k tasks per second are gone: the workers of those
  benchmarks sent completions that the server refused, so none of their tasks was
  completed ([#801](https://github.com/osvaldoandrade/codeq/issues/801)).
