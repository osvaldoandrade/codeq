- In the Compose stack in `deploy/docker-compose/local-dev` the profile `obs` loads
  the alert rules and the dashboard. The health check asks `/readyz`, so nothing
  starts before the server can take tasks
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
