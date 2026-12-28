# Worker subscriptions are gone

Up to v0.8.0 a worker could ask the server to call a URL when a queue has a task:
`POST /v1/codeq/workers/subscriptions` subscribed, and
`POST /v1/codeq/workers/subscriptions/{id}/heartbeat` renewed the subscription.
v0.8.0 deprecated both routes and v0.9.0 has removed them: they answer `404`, and
the server calls no worker any more
([ADR 0025](adr/0025-fan-out-topics.md)).

The call carried no task and was sent once, so a worker had to claim after it and
also when none came. A claim that waits, or a worker stream, brings the task
itself as soon as there is one, and the server needs no way to reach the worker.
v0.8.0 has both, so your workers can change over before you upgrade.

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

In Go, `pkg/workerclient` does all of this with the URL of the server in `HTTPBaseURL`
([Go SDK](../README.md#run-tasks)).

## A worker stream

A worker with many tasks keeps one gRPC connection open and gets them there,
without a request for each. The server listens for streams when
`workerStreamAddr` is set. `pkg/workerclient` uses it when it has the address of the
stream in `Addr` instead. [The gRPC streams](streams.md) says how to write a client in
another language.

## What takes the place of each field

| Subscription | Claim or stream |
|---|---|
| `callbackUrl` | nothing: the worker asks the server |
| `eventTypes` | `commands`. Without them a claim is for the commands that the token names, and `*` names none |
| `deliveryMode`, `groupId` | nothing: a task goes to one worker, however many wait for it |
| `minIntervalSeconds` | nothing: a worker asks when it is free |
| `ttlSeconds` and the heartbeat | nothing: a worker that has gone does not ask |

## Before you upgrade to v0.9.0

Find out whether a worker still subscribes. v0.8.0 tells you:

- It logs one warning per start, `codeq_deprecated_route`, when a worker uses one
  of the two routes for the first time.
- Its metric `codeq_webhook_deliveries_total{kind="queue_ready"}` counts the calls
  by command.
- Every answer of the two routes has a `Deprecation` header, and one that links to
  this page.

Then clean up the configuration:

- Delete `subscriptionMinIntervalSeconds` and `subscriptionCleanupIntervalSeconds`
  (`SUBSCRIPTION_MIN_INTERVAL_SECONDS`, `SUBSCRIPTION_CLEANUP_INTERVAL_SECONDS`).
  v0.9.0 does not start with either, whatever its value.
  `codeq-server --validate` names the ones you have. The Helm charts before v0.8.0
  write both, so upgrade the chart no later than the server. The chart of v0.9.0
  refuses values that have one of them.
- Tokens may keep the scope `codeq:subscribe`. It opens nothing.

## What the upgrade does

While a cluster has nodes of both releases, a node of v0.9.0 answers `404` on the
two routes, and a leader that still runs v0.8.0 goes on calling the workers that
have subscribed. The subscriptions stay stored until the
[cluster version](upgrading.md#the-cluster-version) is 4, when no node needs them.
Then codeQ deletes all of them and logs `codeq_worker_subscriptions_removed` once. A
backup of v0.8.0 can hold subscriptions too: they go in the same way after a restore.
