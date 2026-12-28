- The body of a result callback is an event. Its `type` is `task.completed`,
  `task.failed`, `task.dead_lettered`, `task.cancelled` or `task.expired`, so a
  receiver can tell a task that its worker gave up from one whose attempts ran out.
  `task` has the ID, the command, the status, the attempts and the `metadata`.
  The fields of the body before are still there
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- Every callback has the header `X-CodeQ-Event-Id`, which is the same each time the
  event is sent, and `X-CodeQ-Delivery-Attempt`. An event can arrive more than once,
  as before: a receiver now knows a repeat by its ID
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- A task that has not ended by its absolute deadline sends `task.expired`. It was the
  one way to end a task that called no `webhook`. The status in the event is `EXPIRED`,
  which a receiver that knows the other statuses has not seen before
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- `artifacts` is always a list in a callback. It was `null` for a single result without
  artifacts, and an empty list for one of a batch
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- Nothing of a task is kept past its
  [absolute deadline](https://github.com/osvaldoandrade/codeq/blob/main/docs/absolute-expiry.md),
  also not in a callback that waits for its receiver. One that is sent after the
  deadline says `"contentExpired": true` and has no `result`, `error`, `artifacts` or
  `metadata`
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- The OpenAPI document `api/openapi/codeq.v1.yaml` describes the event and its headers
  as the webhook `taskEnded`, so a tool can make the types of a receiver from it
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- The events start at cluster version 4, together with the stored callbacks. Until
  then the body is the one of v0.8. `docs/callbacks.md` describes the event, how to
  check its signature and what a receiver has to do
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
