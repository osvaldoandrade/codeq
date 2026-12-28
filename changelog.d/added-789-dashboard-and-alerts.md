- `deploy/observability` has a Grafana dashboard and Prometheus alert rules for
  codeQ. [docs/observability.md](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#what-to-alert-on)
  says for each alert what it means and what to do. The rules that were in
  `deploy/docker-compose/local-dev` are gone: two of them asked for a metric that
  never existed, so they never fired
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
