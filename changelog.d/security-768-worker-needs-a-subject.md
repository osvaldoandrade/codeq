- A worker token must name its subject (`sub`), because a lease belongs to a
  worker with a name. The worker routes answer `401 unauthorized` to a token
  without one. On the worker stream `worker_id` in `Hello` can name the worker
  instead, and a session with neither is refused with `UNAUTHENTICATED`. If your
  workers use a custom authentication provider, check that it sets
  `Claims.Subject`; the `static` provider always does
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
