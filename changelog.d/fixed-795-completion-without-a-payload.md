- A worker can complete a task without a `result`: `{"status":"COMPLETED"}` over
  HTTP and `workerclient.Completed(nil)` in Go, one task or a batch. The server
  refused that with `invalid_request`, although the Go client documents nil for
  "no payload". The client only logged a warning, so the task was delivered again
  when its lease ended and landed in the dead-letter queue after its last attempt.
  The fix is in the server and helps workers built with older clients too.
  `GET /v1/codeq/tasks/{id}/result` shows such an outcome without a `result`, and
  its callback has `"result":null`, as the one of a failed task does. `FAILED`
  still needs an `error`
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
