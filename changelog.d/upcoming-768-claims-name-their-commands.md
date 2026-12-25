- From v0.7.0 a claim for which neither the request nor the `eventTypes` of the
  token names a command gets `400 invalid_request`. Today a claim without commands
  under a grant with `*` is for `GENERATE_MASTER` and `GENERATE_CREATIVE`; then `*`
  no longer stands for any command there. Name the commands now: in each claim
  (`commands` over HTTP and in `Ready`, `Commands` in the Go client), or in
  `eventTypes` in place of `*`. Nothing changes for a grant without `*`. The server
  logs a warning about the claims to change, at most once an hour for each tenant,
  with the event `codeq_deprecated_claim`
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
