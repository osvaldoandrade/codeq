- The Go clients for producers and workers can work over HTTP: give the `Config` the URL of
  the server in `HTTPBaseURL` in place of `Addr`. So they no longer need a server that has
  opened its gRPC streams. Both settings take the nodes of a cluster, separated by commas.
  The client goes on to another node when one stops or does not answer, and to the leader
  when a node names it
  ([Go SDK](https://github.com/osvaldoandrade/codeq/blob/main/README.md#go-sdk),
  [#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `pkg/producerclient` creates tasks without a session: `Produce` and `ProduceBatch` are
  methods of the `Client`, which connects by itself. While the server does not answer it
  sends a create again, until the context of the call ends. That makes no second task,
  because the client gives an ID to a create that has no ID and no key. `Get`, `Result` and
  `WaitResult` read a task, and `Cancel` withdraws it
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `Publish` of `pkg/producerclient` gives a message to the subscriptions of a topic. The
  client sends it again until each of them has its task, and none gets two. A worker finds
  the message in `Task.MessageID` and `Task.Subscription`
  ([Go SDK](https://github.com/osvaldoandrade/codeq/blob/main/README.md#publish-messages),
  [#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `pkg/workerclient` keeps the lease of a task while its handler runs, so a handler can
  take as long as it needs. `Config.OnSettled` hears for each task whether the server has
  stored what the handler returned. `Task.ReportProgress` stores the progress of a task,
  `FailedWith` fails one with a result, and `Completed` takes any value that encodes to a
  JSON object ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `Config.TokenSource` of the Go clients returns a new token when the server refuses the
  one in use ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `domain.RetryAfter(err)` says whether the request that failed with `err` can succeed
  later, and when. An error of the HTTP API has a `RequestID`, under which the server has
  the request in its log and in the audit trail
  ([errors](https://github.com/osvaldoandrade/codeq/blob/main/docs/errors.md#go),
  [#795](https://github.com/osvaldoandrade/codeq/issues/795)).
