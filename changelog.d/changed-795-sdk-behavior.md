- **Upgrade your servers first, and then build your programs with the Go clients of this
  release.** On the gRPC streams the clients use the names of v0.9.0, which an older server
  does not know. Over HTTP they work with v0.8.0 as well. Programs that were built with
  v0.8.0 go on working with a server of this release
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `Run` of `pkg/workerclient` goes on until its context ends, and returns `nil` then, not
  `context.Canceled`. When the connection breaks or its node stops, it connects again and
  reports the tasks in hand there, where it used to return. It returns an error only when
  the server refuses the token or a setting for good. If your program calls `Run` in a loop,
  let the loop end once `ctx.Err() != nil`. A client has one `Run` at a time and refuses a
  second one ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- When its context ends, `Run` takes no more tasks and waits up to 25 seconds for the
  handlers, whose contexts used to end at once. What is not done by then goes back to the
  queue. If something kills your program less than 30 seconds after it has told it to stop,
  set `Config.DrainTimeout` ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- The worker client renews the leases of its tasks. **The token of a worker needs the scope
  `codeq:heartbeat` for that, and `codeq:nack` to give a task back unused**, for which
  `Abandon` needed `codeq:abandon`. A handler that hangs keeps its task, so give the work in
  it a time limit ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `LeaseSeconds` of the worker client no longer has to cover the longest task. It is how
  long it takes until another worker gets the tasks of one that is gone. With at least 60
  seconds, and at least 30 more than `shutdown.gracePeriodSeconds` of the server, a node
  that stops does not have to wait for the handlers of the worker: their results go to the
  next leader. If you raised the grace period for long tasks, you can lower it again
  ([how long a stop takes](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#how-long-a-stop-takes),
  [#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- Without a `WorkerID` the worker client makes a name of the host and a random part. Before,
  the server took the subject of the token. A `WorkerID` has 1 to 255 printable ASCII
  characters and no space at either end
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- What a handler does wrong has other consequences in the worker client. The empty
  `workerclient.Result{}` completed the task, and now gives it back as `NackWithBackoff`
  does. So does a panic, which ended the program; it is in the log with its stack. A result
  that is no JSON object, or larger than the server takes, now fails the task at once,
  because the next delivery would do the work for the same end
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
