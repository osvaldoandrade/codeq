- `POST /v1/codeq/tasks/claim/batch` takes `waitSeconds`: it waits up to 30 seconds
  for a first task and then takes what is there. While a node of the cluster still
  runs v0.7.0 the wait can end early: with `204` at once if that node is the leader,
  and with `504` after 10 seconds if it forwards the claim
  ([#906](https://github.com/osvaldoandrade/codeq/issues/906)).
