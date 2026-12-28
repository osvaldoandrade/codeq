- From v0.9.0 the worker routes answer `403` with `forbidden` to a valid token that
  has no subject (`sub`), no `eventTypes` or no scope at all. A worker token without
  `eventTypes` gets the same from `GET /v1/codeq/tasks/{id}`,
  `GET /v1/codeq/tasks/{id}/result` and `GET /v1/codeq/raft/status`. v0.8.0 answers
  `401` with `unauthorized`, as it does to a token that is not valid. The `message`
  says what the token lacks. If your worker gets a new token after a `401`, see to it
  that it reports a `403` as an error: a new token of the same kind does not help
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- From v0.9.0 `GET /v1/codeq/admin/queues` always answers with a list that has one
  entry for each queue. v0.8.0 does so when you ask for it with `format=list`, and
  v0.9.0 takes that parameter too, so you can change your client now. Without it
  v0.8.0 answers with a number for each queue and state, as v0.7.0 does:

  ```json
  {"codeq:q:generate_master:acme:pending:3": 12, "codeq:q:generate_master:acme:dlq": 1}
  ```

  In the list, `pending:<priority>` is in `ready` and in `readyByPriority`, `inprog`
  is `inProgress`, and a pause is `paused: true`:

  ```json
  {"queues": [{"command": "generate_master", "ready": 12, "delayed": 0, "inProgress": 0, "dlq": 1, "readyByPriority": [{"priority": 3, "count": 12}], "paused": false}]}
  ```

  The list has pages of 100 queues, or of as many as you ask for with `limit`, up to
  500: read the next one with `cursor=<nextCursor>` until an answer has no
  `nextCursor` ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
