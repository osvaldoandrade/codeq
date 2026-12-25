- A claim for no command gets `400 invalid_request`, and on the worker stream a
  `ServerError` with that code. A claim is for the commands it names, or else for
  the ones that the `eventTypes` of its token list, and `*` lists none. Until now
  a claim without commands under a grant with `*` was for `GENERATE_MASTER` and
  `GENERATE_CREATIVE`; with `["*", "render"]` it is for `render` now. Name the
  commands in each claim (`commands` over HTTP and in `Ready`, `Commands` in the
  Go client, whose `Run` returns the refusal), or list them in `eventTypes`.
  v0.6.0 logs a warning with the event `codeq_deprecated_claim` for each tenant
  that has claims to change
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
