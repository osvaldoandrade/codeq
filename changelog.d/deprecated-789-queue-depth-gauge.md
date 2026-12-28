- The gauge `codeq_queue_depth` is deprecated, as v0.7.0 announced, and v0.9.0 removes
  it. Until then it has the same numbers as `codeq_queue_tasks{state="ready"}`, so it
  is right now after a `nack`, a restart and a change of the Raft leader too
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
