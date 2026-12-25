- A worker token must name its subject (`sub`), because a lease belongs to a
  worker with a name. The worker routes answer `401 unauthorized` to a token
  without one. On the worker stream `worker_id` in `Hello` can name the worker
  instead, and a session with neither is refused with `UNAUTHENTICATED`. If your
  workers use a custom authentication provider, check that it sets
  `Claims.Subject`; the `static` provider always does
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- A topic-controller token (`codeq:topics:manage`) opens no stream. The producer
  stream and the worker stream refuse it with `PERMISSION_DENIED`
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- A blank entry in the `eventTypes` of a token grants nothing. A token with only
  blank entries is refused on the worker routes and on the worker stream, like one
  without `eventTypes`, and a blank entry next to a command is ignored
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
