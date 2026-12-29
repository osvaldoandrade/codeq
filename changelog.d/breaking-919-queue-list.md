- `GET /v1/codeq/admin/queues` always answers with a list that has one entry for each
  queue. v0.8.0 does so for `format=list` only, and answers any other request with a
  number for each queue and state:

  ```json
  {"codeq:q:generate_master:acme:pending:3": 12, "codeq:q:generate_master:acme:dlq": 1}
  ```

  In the list, `pending:<priority>` is in `ready` and in `readyByPriority`, `inprog`
  is `inProgress`, and a pause is `paused: true`:

  ```json
  {"queues": [{"command": "generate_master", "ready": 12, "delayed": 0, "inProgress": 0, "dlq": 1, "readyByPriority": [{"priority": 3, "count": 12}], "paused": false}]}
  ```

  A page has 100 queues, or as many as you ask for with `limit`, up to 500. Read the
  next one with `cursor=<nextCursor>` until an answer has no `nextCursor`.

  Change your client before you upgrade: let it send `format=list` and read the list.
  Then it gets the same from v0.8.0 and from v0.9.0, also while the nodes of a cluster
  run different versions. v0.9.0 ignores the parameter, so you can leave it out later
  ([#919](https://github.com/osvaldoandrade/codeq/issues/919)).
