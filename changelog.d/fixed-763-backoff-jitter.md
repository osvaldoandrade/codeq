- The jitter of `exp_full_jitter`, the default, and `exp_equal_jitter` is
  random. Every delay was drawn from a new source with the same seed, so tasks
  that failed together got equal delays and retried together
  ([#763](https://github.com/osvaldoandrade/codeq/issues/763)).
- The exponential backoff policies stay at `backoffMaxSeconds` for a task with
  more than about sixty attempts. The delay no longer fitted an integer, which
  on amd64 requeued such a task without a delay or, with `exp_equal_jitter`,
  made the server panic
  ([#763](https://github.com/osvaldoandrade/codeq/issues/763)).
