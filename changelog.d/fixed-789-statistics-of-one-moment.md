- `GET /v1/codeq/admin/queues/{command}` counts all states of a queue at one moment.
  A task that went from one state to another while the server counted could be
  missing in the answer, or be in it twice
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
