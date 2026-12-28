- `updatedAt` of a task whose delay is over is the time at which the delay ended. It
  was the time at which the next claim noticed that, which can be much later in a
  queue without workers
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
