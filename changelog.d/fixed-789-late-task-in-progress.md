- A task in progress that passes its absolute deadline (`expiresAt`) counts as in
  progress until the server removes it, in `GET /v1/codeq/admin/queues/{command}`
  as toward `maxInFlight`. The next claim of its queue used to take it out of the
  answer while it still held its place
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
