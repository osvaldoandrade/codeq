- The metric `codeq_upcoming_refusal_total` and the log event
  `codeq_upcoming_refusal` are gone. v0.5.16 used them to announce the
  requests that this release refuses. Remove them from your dashboards and
  alerts: a request over a limit is now answered with an error, see
  `docs/limits.md`
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
