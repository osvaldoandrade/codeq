# Worker subscriptions are deprecated

A worker can ask the server to call a URL when a queue has a task:
`POST /v1/codeq/workers/subscriptions` subscribes, and
`POST /v1/codeq/workers/subscriptions/{id}/heartbeat` renews the subscription.
Both routes are deprecated in v0.8.0 and work as before. v0.9.0 removes them
([ADR 0025](adr/0025-fan-out-topics.md)).

The call carries no task and is sent once, so a worker has to claim after it and
also when none comes. A claim that waits, or a worker stream, brings the task
itself as soon as there is one, and the server needs no way to reach the worker.
If neither can replace the call for you, say so in
[#792](https://github.com/osvaldoandrade/codeq/issues/792) before v0.9.0.

The callback for a result, `webhook` of a task, is something else and stays.

## A claim that waits

Give the claim `waitSeconds`, up to 30:

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks/claim \
  -H 'Authorization: Bearer <worker-token>' \
  -H 'Content-Type: application/json' \
  -d '{"commands":["GENERATE_MASTER"],"leaseSeconds":120,"waitSeconds":30}'
```

While the queue is empty the server holds the request. Create a task in another
terminal:

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks \
  -H 'Authorization: Bearer <producer-token>' \
  -H 'Content-Type: application/json' \
  -d '{"command":"GENERATE_MASTER","payload":{"jobId":"j-123"}}'
```

The claim is answered at once, with `200` and the task. If none comes it is
answered with `204` when the time is up, and the worker claims again. The HTTP
client of the worker, and a proxy on the way, have to wait for longer than
`waitSeconds`.

## A worker stream

A worker with many tasks keeps one gRPC connection open and gets them there,
without a request for each. The server listens for streams when
`workerStreamAddr` is set. In Go, `pkg/workerclient` does the work
([Go SDK](../README.md#go-sdk)); for another language, generate a client from
[`workerpb.proto`](../pkg/api/workerpb/workerpb.proto).

## What takes the place of each field

| Subscription | Claim or stream |
|---|---|
| `callbackUrl` | nothing: the worker asks the server |
| `eventTypes` | `commands`. Without them a claim is for the commands that the token names, and `*` names none |
| `deliveryMode`, `groupId` | nothing: a task goes to one worker, however many wait for it |
| `minIntervalSeconds` | nothing: a worker asks when it is free |
| `ttlSeconds` and the heartbeat | nothing: a worker that has gone does not ask |

## Before you upgrade to v0.9.0

Find out whether a worker still subscribes:

- The server logs one warning per start, `codeq_deprecated_route`, when a worker
  uses one of the two routes for the first time.
- The metric `codeq_webhook_deliveries_total{kind="queue_ready"}` counts the
  calls by command.
- Every answer of the two routes, a refusal included, has a link to this page and
  the date since when they are deprecated, 2026-12-25, in the form of
  [RFC 9745](https://www.rfc-editor.org/rfc/rfc9745):

  ```
  Deprecation: @1798156800
  Link: <https://github.com/osvaldoandrade/codeq/blob/main/docs/worker-subscriptions.md>; rel="deprecation"; type="text/html"
  ```

Then clean up the configuration:

- Delete `subscriptionMinIntervalSeconds` and `subscriptionCleanupIntervalSeconds`
  (`SUBSCRIPTION_MIN_INTERVAL_SECONDS`, `SUBSCRIPTION_CLEANUP_INTERVAL_SECONDS`).
  v0.9.0 refuses to start with either, whatever its value.
  `codeq-server --validate` names the ones you have. The Helm charts before v0.8.0
  write both, so upgrade the chart no later than the server.
- Tokens may keep the scope `codeq:subscribe`. From v0.9.0 on it opens nothing.
