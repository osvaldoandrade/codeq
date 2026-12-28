- `metrics.tenantLabel: true` (`METRICS_TENANT_LABEL`) gives the metrics about queues
  the label `tenant`. It is off by default, because everybody who can read
  `GET /metrics` sees the IDs of the tenants then. `metrics.maxSeries` bounds the
  queues that have series of their own, see
  [Series per command](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#series-per-command)
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
