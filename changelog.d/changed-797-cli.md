- `codeq worker start` gives a task back with a delay of 5 seconds. It got the same task
  again at once, hundreds of times in a second
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `--wait-seconds` of `codeq worker start` does nothing any more, and the command says
  so. The worker waits up to 30 seconds for a task
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- While no node leads the cluster, a command tries again for up to 30 seconds, or 90 when
  it is about many tasks. It failed at once. `codeq task create` gives the task an ID
  before it sends it, unless it has an idempotency key, so that no try makes a second
  one ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- A name that is no command, as in `codeq task lst`, is an error with the exit status
  `1`. It showed the help and ended with `0`
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
