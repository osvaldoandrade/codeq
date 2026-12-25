- Every HTTP response with a status of 400 or above now has the body
  `{"error": "<code>", "message": "<text>"}`, the readiness probes included.
  `error` used to be a code on some routes and a sentence on others; it is
  always a stable `snake_case` code now, and the sentence is in `message`. A
  client that matches the text of `error` has to match the code. The codes
  that existed keep their spelling and their status, except `not-owner`, which
  is `not_lease_owner`, `not-in-progress`, which is `task_not_in_progress`,
  and `request_too_large`, which is `payload_too_large`. `docs/errors.md`
  lists every code, its status and which requests are safe to send again
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- Heartbeat, progress, nack, abandon and result now answer alike. An unknown
  task is `404 task_not_found`; heartbeat and abandon answered `500`. A task
  that nobody holds, because it was requeued or is finished, is
  `409 task_not_in_progress` for every worker; its former holder got
  `403 not-owner` from most routes, and a heartbeat of a finished task was
  accepted. `403 not_lease_owner` means that another worker holds the task. A
  worker that reads one of the three has lost the task and should stop
  working on it
  ([#736](https://github.com/osvaldoandrade/codeq/issues/736)).
- In Raft mode a write that fails in replication is no longer answered with a
  `4xx` or a `500`. A write that never entered the log is forwarded to the new
  leader, or answered with `503 leader_unavailable` and `Retry-After`. A write
  that did, for example because the leader lost its quorum while committing
  it, is `504 outcome_unknown` without `Retry-After`: it may have been
  applied, so send a create again only with the same `taskId` or
  `idempotencyKey`
  ([#815](https://github.com/osvaldoandrade/codeq/issues/815)).
- An administrator route answers `403 forbidden`, no longer `401`, to a valid
  token without administrator authority. `401 unauthorized` now always means
  that the token itself was not accepted
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- A failure of the storage is `500 internal`. Reading a task or a result
  answered `404` to it, and a create or a claim `400`, so a client could take
  a failing disk for a task that does not exist. The reason is in the log of
  the server and no longer in the response
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- The items of a batch create and of a batch of results have the code in
  `error` and the text in `message`. A batch of results completes only the
  tasks whose result was stored; it used to complete the others too
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- A cleanup (`POST /v1/codeq/admin/tasks/cleanup`) and a subscription
  heartbeat with a body that is not valid JSON are refused with `400`. They
  ran with the defaults. The body is still optional
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- On the gRPC streams `CreateAck`, `ResultAck`, `HeartbeatAck`, `NackAck` and
  `AbandonAck` have a new field `code` with the codes of the HTTP API, and
  `ServerError.code` holds the same codes instead of the name of a gRPC
  status. `error_message` stays and starts with the code
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- The Go clients return the code: the error of a refused create is a
  `domain.Error`, which `errors.Is(err, domain.ErrTaskIDConflict)` and
  `domain.CodeOf(err)` read. `workerclient.Client.Run` returns when the server
  refuses its claims for what they ask, such as a command the token does not
  cover; it used to wait forever. In `pkg/domain`, `StorageCapacityCode` is
  removed (use `ErrStorageCapacity`) and `BatchSubmitResponse.Error` is
  replaced by `Err`, an `error`
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
