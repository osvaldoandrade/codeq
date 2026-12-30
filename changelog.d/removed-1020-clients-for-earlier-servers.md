- The Go clients no longer work around a server of an earlier release. `pkg/workerclient`
  with a `BatchSize` over HTTP asks for a batch and for nothing else: it does not ask for
  a single task after an empty answer. `adminclient.Client.ListQueues` returns what the
  server sent, without `feature_unavailable` for a server that cannot list its queues.
  The error for a stream address behind which no stream of codeQ is says
  `is not the worker stream of a codeQ server`, without a release in it. Run the clients
  of this release against servers of this release
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
