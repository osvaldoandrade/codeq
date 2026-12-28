- `metrics.maxSeries` (`METRICS_MAX_SERIES`, 2000 unless set) bounds how many
  commands have series of their own in `GET /metrics`. Clients make up commands, and
  the series of each one stayed in memory until the server stopped. Now the first
  2000 that a server meets keep theirs, and all others count under
  `command="_other"`. `codeq_metrics_folded_total` says how often that happened. With
  more commands than that, raise the setting to go on seeing each of them, see
  [Series per command](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#series-per-command)
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
