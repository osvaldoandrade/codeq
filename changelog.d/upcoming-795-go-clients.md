- From v0.9.0 `Run` of `pkg/workerclient` connects again by itself when the
  connection breaks or its node goes away. Today it returns then. It ends when its
  context does, and returns `nil` for that, not `context.Canceled`. It still returns an
  error when the server refuses the token or a setting for good. If your program calls
  `Run` in a loop, let the loop end once `ctx.Err() != nil`, which works with this
  release too. A loop that waits for `context.Canceled` would never end
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- From v0.9.0 `Run` waits up to 25 seconds for its handlers once its context has ended,
  and their contexts end only after that. Today they end at once. If something kills
  your program less than 30 seconds after it has told it to stop, set the new
  `Config.DrainTimeout` when you upgrade
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- From v0.9.0 the worker client renews the lease of a task for as long as its handler
  runs. Today another worker gets the task when the lease ends. A handler that hangs
  then keeps its task, so give the work in your handlers a time limit. The token of a
  worker needs the scope `codeq:heartbeat` for this, and `codeq:nack` where
  `workerclient.Abandon` needs `codeq:abandon` today. Add both before you upgrade
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- From v0.9.0 a worker client without a `WorkerID` makes a name of the host and a random
  part. Today the server takes the subject of the token. Set `WorkerID` to that subject
  if you look for it in the `workerId` of a task, or if you report over HTTP about tasks
  that came on the stream
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- The Go clients of v0.9.0 speak only the new services on the worker stream and the
  producer stream, which a server has from v0.9.0 on. Upgrade your servers first, and
  then the programs that are built with `pkg/workerclient` or `pkg/producerclient`.
  Programs that are built with this release keep working until your servers run v1.0.0
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- Four smaller changes come to the worker client with v0.9.0. A `WorkerID` has 1 to 255
  printable ASCII characters and no space at either end, where today any text works. A
  handler that returns the empty `workerclient.Result{}` gives its task back, where
  today that completes the task. A client has one `Run` at a time and refuses a second
  one, so make a client for each. `Config.IdleBackoff` has no effect any more, because
  the client chooses its pauses itself
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- v1.0.0 removes some names of the Go clients, among them `Connect` and `Session` of
  `pkg/producerclient`. v0.9.0 still has them, marks them as deprecated and says what
  takes their place, so there is nothing to do before
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
