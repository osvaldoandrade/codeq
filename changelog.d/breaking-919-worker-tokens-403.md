- The worker routes answer `403` with `forbidden` to a valid token that has no subject
  (`sub`), no `eventTypes` or no scope at all. A worker token without `eventTypes` gets
  the same from `GET /v1/codeq/tasks/{id}`, `GET /v1/codeq/tasks/{id}/result` and
  `GET /v1/codeq/raft/status`. v0.8.0 answers `401` with `unauthorized`. A `401` now
  always means that the token is missing or not valid. If your worker gets a new token
  after a `401`, see to it that it reports a `403` as an error: a new token of the same
  kind does not help ([#919](https://github.com/osvaldoandrade/codeq/issues/919)).
