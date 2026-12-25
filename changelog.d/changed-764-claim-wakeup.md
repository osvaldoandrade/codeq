- A worker that waits gets a new task within milliseconds. A claim with
  `waitSeconds` used to look for a task every 250 ms and a `Ready` on the
  worker stream every 50 ms. Both now sleep until a task becomes ready or a
  delayed task is due, so idle workers cost next to nothing: each one looks
  again every 5 seconds as a safeguard. The new metric
  `codeq_claim_attempts_total` counts the attempts by `outcome` (`claimed`,
  `empty`, `error`)
  ([#764](https://github.com/osvaldoandrade/codeq/issues/764)).
- A `Ready` on the worker stream waits until there is a task for it or the
  worker closes its side of the stream. The server used to drop it without
  an answer after about 30 seconds, and that slot of a Go worker then got no
  more tasks. If your own client sends `Ready` again after a silence, stop
  doing so: each `Ready` the server holds now gets its own task
  ([#764](https://github.com/osvaldoandrade/codeq/issues/764)).
- A claim with `waitSeconds` that moves to a new Raft leader in the middle of
  its wait waits there only for the time that is left. It used to start
  over, so a client could wait almost twice as long as it asked
  ([#764](https://github.com/osvaldoandrade/codeq/issues/764)).
