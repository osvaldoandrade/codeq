# Errors

Every HTTP response with a status of 400 or above has this body:

```json
{"error": "task_not_found", "message": "no such task"}
```

- `error` is a code from the table below. A code keeps its spelling, its
  meaning and its status. Match on it.
- `message` says the same in words, for people. It may change in any release.
- Some answers have more fields. `validation_failed` names the refused
  `field`, `rate_limited` has `scope`, `operation` and `retryAfterSeconds`, a
  refused batch create has the `index` of the item that refused it, a failed
  [publish](subscriptions.md#when-a-publish-fails) has the `messageId` to repeat it
  with, and a failed readiness probe has the result of its checks.

A client should treat a code it does not know by its status: later releases
may add codes ([compatibility](compatibility.md#the-http-api)).

## Codes

| Code | Status | When |
|---|---|---|
| `invalid_request` | 400 | The request is wrong: a malformed body, a missing or malformed field, two options that exclude each other, or a value over a [limit](limits.md). The message says what. |
| `unauthorized` | 401 | The request has no token, or one that is not valid: the header `WWW-Authenticate` has `error="invalid_token"` then. |
| `forbidden` | 403 | The token is valid and does not allow the request: it lacks a [scope](security/scopes.md), for example, or the token of a worker lacks its subject or its `eventTypes`. The message says what is missing. A new token of the same kind gets the same answer. |
| `binding_scope_denied` | 403 | The binding inside a binding-scoped token is not valid. |
| `route_not_allowed` | 403 | A binding-scoped token was used on a route its policy does not cover. |
| `event_type_not_allowed` | 403 | The token does not cover the command: a claim outside its event types, or a create or a cancel of a reserved `cf-` command. |
| `webhook_not_allowed` | 403 | A binding-scoped token tried to set a `webhook`. |
| `not_lease_owner` | 403 | Another worker holds the lease of the task. A binding-scoped token gets it for every task it does not hold, an unknown one included. |
| `batch_refused` | 403 | Producer stream only: another create of the batch was refused, so none of it was created. |
| `not_found` | 404 | No such route, topic or schedule, or the task has no result yet. |
| `task_not_found` | 404 | The tenant of the token has no such task. A task of another tenant and a task past its `expiresAt` get the same answer. |
| `task_in_progress` | 409 | A worker holds the task, so it cannot be deleted. |
| `task_not_in_progress` | 409 | No worker holds the task: it waits to be claimed, or it is finished. |
| `task_already_finished` | 409 | The task ended before the request to cancel it. A task that has failed is in the dead-letter queue, where `DELETE` removes it. |
| `cancel_not_requested` | 409 | A result with the status `CANCELLED` for a task that nobody has asked to cancel. The worker still holds the task. |
| `task_not_in_dlq` | 409 | The task is not in the dead-letter queue, so it cannot be requeued. |
| `idempotency_conflict` | 409 | The idempotency key belongs to a task the caller may not see. |
| `task_id_conflict` | 409 | The task ID belongs to a task of another tenant. In a topic with an [absolute deadline](absolute-expiry.md) also: the create repeats an earlier one, by its task ID, `idempotencyKey` or `deduplicationKey`, and has another command or payload. For a [publish](subscriptions.md#repeating-a-publish): the ID belongs to a message with another payload or other metadata, a task of the message would get an ID that is taken, or more than 1,024 other task IDs on a shard begin with the ID of the message and a colon. |
| `topic_in_use` | 409 | The topic still has subscriptions, so it cannot be deleted and `absoluteExpiry` cannot be turned on. Or it has an absolute deadline and still holds tasks, or the records that refuse their replay, so it cannot be deleted and `absoluteExpiry` cannot be turned off. |
| `subscription_in_use` | 409 | Tasks still wait in the [subscription](subscriptions.md#deleting), so it cannot be deleted. `purge=true` deletes them with it, and gets this answer when more of them wait than one request deletes: send it again. |
| `member_refused` | 409 | Raft: the node cannot take the part in the cluster that the request gives it. It runs a release the cluster has moved past, it belongs to another cluster or has data from before this one [went on without lost members](cluster-operations.md#when-the-quorum-is-lost-for-good), another node answers its address, `raft.peerHTTPAddrs` gives it another address, it cannot lead, or it is to be given up as lost and answers. The message says which. |
| `quorum_at_risk` | 409 | Raft: the change would leave a shard group with too few voters that can confirm a write, or nobody can take over the leadership. The message says who is missing. If that node runs, it may only have been slow: [repeat the request](cluster-operations.md#remove-a-node) a few seconds later. |
| `backup_in_progress` | 409 | The node is taking a [backup](recovery.md) already. It takes one at a time. |
| `leadership_split` | 409 | Raft: a [backup](recovery.md) needs one node that leads every shard, and several lead them. `leaders` has the node of each shard. |
| `task_expired` | 410 | A create names a deadline that has passed, or the ID of a task that expired. |
| `payload_too_large` | 413 | The request body is over [`limits.maxBodyBytes`](limits.md), or over the fixed limit of a route that carries no payload. |
| `validation_failed` | 422 | A field of a topic or of a schedule breaks its rules. `field` names it. |
| `rate_limited` | 429 | The tenant sends more requests than its [rate limit](limits.md#rate-limits) allows. A worker stream answers it to a `Ready` when it [holds too many](limits.md#on-the-streams) open. |
| `queue_full` | 429 | The queue, one command of one tenant, holds as many waiting tasks as [`limits.maxQueuedPerQueue`](limits.md#quotas) allows. Only new tasks are refused: a nack, a requeue or the end of a lease always puts a task back. |
| `quota_exceeded` | 429 | The tenant has as many topics or schedules as it may, or the topic as many subscriptions ([quotas](limits.md#quotas)). Only a new one is refused; storing one that exists always works. |
| `storage_capacity` | 429 | The data volume is above its admission threshold. Only new tasks and [backups](recovery.md) are refused, so the queue drains ([storage safety](storage-safety.md)). |
| `absolute_expiry_capacity` | 429 | The budget for tasks with an absolute deadline is used up ([absolute expiry](absolute-expiry.md)). |
| `internal` | 500 | The server failed. The reason is in its log, under the request ID that the response has in `X-Request-Id`. |
| `leader_forward_interrupted` | 502 | Raft: a follower sent the request to the leader and the connection broke before the answer. |
| `leader_unavailable` | 503 | Raft: no leader can take the request now, the node that got it could not confirm with a majority that it still leads, or it has no tasks to answer from: it is empty and does not know yet whether it is new, waits to be added to the cluster, was removed, is loading a snapshot of the shard, or [applies its log again](storage-safety.md#restart-of-a-raft-voter) after a start. The write was not applied. Below cluster version 3 only the leader takes a [backup](recovery.md#which-node-takes-it), and the message names it. |
| `not_leader` | 503 | Streams only: the node leads no shard of the Raft cluster, so it has no tasks to hand out and takes none. |
| `auth_unavailable` | 503 | The token could not be checked, because the key set of its issuer is not available. |
| `publish_incomplete` | 503 | Some subscriptions of the topic have the message of a [publish](subscriptions.md#when-a-publish-fails), and others may be without it. The message of the error says why. |
| `feature_unavailable` | 503 | The installation does not offer the feature. The message names the setting that turns it on, the [cluster version](upgrading.md#the-cluster-version) it needs, or the node of another release that has to be upgraded first. |
| `not_ready` | 503 | A readiness probe failed. |
| `member_not_ready` | 503 | Raft: the node that is being added does not answer yet, or has not caught up with the log yet. |
| `leader_forward_timeout` | 504 | Raft: a follower sent the request to the leader and got no answer in time. |
| `outcome_unknown` | 504 | Raft: the write is in the log of the leader and it never became known whether it was committed, for example because the leader lost its quorum. |

## Which requests to send again

| Answer | Send it again? |
|---|---|
| `leader_unavailable`, `not_leader`, `auth_unavailable`, `rate_limited`, `queue_full`, `storage_capacity`, `absolute_expiry_capacity` | Yes, any request, after the seconds in `Retry-After`, or in `retry_after` on a [stream](#streams). Nothing was written. After `not_leader` another node can take it at once. |
| `member_not_ready` | Yes, the same request, after the seconds in `Retry-After`. It goes on where the last one stopped. |
| `outcome_unknown`, `leader_forward_timeout`, `leader_forward_interrupted` | The request may or may not have been applied. Send a create again only with the same `taskId` or `idempotencyKey`, which gives back the task if it exists. Send a publish again with the `messageId` of the answer. Every [run of a schedule](schedules.md#run-now) creates a task, so look for that task first. Any other request is safe to send again. These answers have no `Retry-After`. |
| `publish_incomplete` | Yes, with the `messageId` of the answer, until the answer is `202`. A repeat stores only what is missing. The answer has no `Retry-After`: wait a second, and longer each time. |
| `internal` | It may help, with the same care as for an unknown outcome. |
| Every other code | No. The same request gets the same answer until something else changes. |

Over HTTP a node waits for up to two seconds for a leader before it answers a write
with `leader_unavailable`. That is long enough when a node is
[stopped](cluster-operations.md#stop-a-node), and for most elections after a failure.
In a cluster that has lost its quorum every write is refused after these two seconds.
A node that has the address of no other one (`raft.peerHTTPAddrs`) refuses it at once.
Claims, the streams and the commands about the members of the cluster do not wait.

A request that works on many tasks, such as a requeue of a dead-letter queue
or a cleanup, may have done a part of its work before it failed. Sending it
again goes on from there.

## Operations of a lease holder

Heartbeat, progress, nack, defer, abandon and result check the task in one
order:

1. The tenant of the token has no such task: `404 task_not_found`.
2. Nobody holds the task: `409 task_not_in_progress`.
3. Another worker holds it: `403 not_lease_owner`.

A worker that gets any of the three has lost the task. It should stop working
on it.

Over HTTP the worker is the name in the header `X-Worker-Id`, or the subject of the
token without one. Processes that share a token and send no name are one worker, so
none of them gets `not_lease_owner` because of another.

A result with the status `CANCELLED` passes one more check: when nobody has
asked to cancel the task it gets `409 cancel_not_requested`, and the worker still
holds the task. A result that arrives twice gets `task_not_in_progress` the second
time.

The end of the lease alone refuses nothing. A worker that is late still acts on
its task until the server has taken it back, and a result the server accepted
is final.

## Batches

`POST /v1/codeq/tasks/batch` and `POST /v1/codeq/tasks/batch/results` answer
`200` with one entry per item. A refused item has `error` and `message` in
place of its task or result, and the other items are not affected by it. A
batch claim that failed after it claimed some tasks answers with those tasks
and adds `error` and `message`.

The whole batch is refused, with the body of any other error, when

- its body is malformed or over a limit, or it has too many items,
- one item needs a permission the token does not have,
- nothing of it was written because no leader can take it
  (`leader_unavailable`), or
- it is a batch of results of which none was stored because the server failed
  (`internal`, `outcome_unknown`). In a batch create each item has its own answer
  then.

Any other refusal is the answer to its item alone, even when every item of the
batch is refused.

The tasks of a batch create are written together, with one write for each shard.
When a write fails, every task in it has the same `error`, and the tasks of another
write are not affected. After `outcome_unknown` each of them may have been created,
so send such an item again as you would a single create: only with the same `taskId`
or `idempotencyKey`.

An item that was written keeps its answer whatever happens to the others. An
item that was answered from what is stored, a task that a create joined or a
result that was refused, gets `leader_unavailable` when the node cannot confirm
that it still leads. Nothing was written for that item.

## Streams

[The streams](streams.md) use the same codes. When the server does not do what a message
asks for, its answer has a `Refusal`:

- `code` is a code from the table above, and `message` says the same in words.
- `retry_after` is how long to wait before the same message can succeed, like
  `Retry-After` over HTTP. It is there when nothing was written and the reason passes by
  itself.

The refusal is in the `refusal` of the ack, whose `ok` is false then, in the
`ReadyRefused` that answers a `Ready`, or in a `ServerError` when the failure belongs to
no message of the client.

A `PublishAck` with a refusal has a `message_id` in the cases in which the answer over
HTTP has a `messageId`, and it means the same.

The server forgets a `Ready` that it refuses. A worker sends another one when
`retry_after` is over, or it gets no more tasks. Without a `retry_after`, wait a little,
and longer each time. After `invalid_request`, `event_type_not_allowed` and `forbidden`
the next one is refused as well, so the worker needs another setting or another token.

When the server ends a stream, the client gets a gRPC status. If the server has refused
the `Hello`, or the node leads no shard, the status has the same `Refusal` in its details:

| Status | Code | What it means |
|---|---|---|
| `UNAUTHENTICATED` | `unauthorized` | The token is missing or not valid. Get another one |
| `PERMISSION_DENIED` | `forbidden`, `route_not_allowed` | The token is valid and does not allow the stream. The text says what is missing. Another token of the same kind does not help |
| `INVALID_ARGUMENT` | `invalid_request` | The `worker_id` is not a name that the server takes |
| `FAILED_PRECONDITION` | `invalid_request` | The first message was not `Hello` |
| `UNIMPLEMENTED` | none | The server has no stream of this name. The client is from before v0.9.0, or the server is ([what to change](streams.md#from-the-names-before-v090)). Trying again does not help |
| `UNAVAILABLE` | `not_leader` | The node leads no shard. The `ServerError` before the end says where the leader is ([in a cluster](streams.md#in-a-cluster)) |
| `UNAVAILABLE` | `auth_unavailable` | The server cannot check the token now. Wait for `retry_after` |
| `DEADLINE_EXCEEDED` | none | `Hello` did not come within 10 seconds. The same one can succeed on another stream |
| `RESOURCE_EXHAUSTED` | none | A message was larger than the listener takes ([limits](limits.md#on-the-streams)). Send smaller ones |
| `UNAVAILABLE` | none | The node has ended the stream after a `Drain`, it is no member of its cluster, or it is gone. Open a new connection, to another node if there is one, and wait longer each time. A stream on the old connection [comes to the same node again](streams.md#when-a-stream-ends) |
| Any other | none | The connection is broken. Do the same |

A node that stops, or was removed from its cluster, tells the client with a `Drain` first.
[In a cluster](streams.md#in-a-cluster) says what the client does then.

## Go

`pkg/domain` has one value per code, and `errors.Is` matches it whatever the
message says. `domain.RetryAfter` says whether the same request can succeed later,
and when:

```go
id, err := client.Produce(ctx, request)
wait, later := domain.RetryAfter(err)
switch {
case later:
	// nothing was written, and the reason passes: try again after wait
case errors.Is(err, domain.ErrTaskIDConflict):
	// the ID is taken
}
```

`domain.CodeOf(err)` returns the code of any error, and `errors.As` finds the
`*domain.Error` itself. For a request over HTTP it has the `RequestID` under which the
server has the request in its log and in the [audit trail](audit.md). The body of an
HTTP error decodes into a `domain.Error`.

The [three clients](../README.md#go-sdk) send a request again by themselves when that is
safe, as [the table](#which-requests-to-send-again) says. A full queue, a rate and the
like are for you to decide about, so these errors come back at once.

- **`pkg/producerclient`** goes on until the context of the call ends, while no node
  answers or leads, and while nobody knows whether the request was applied. The error
  then matches that of the context, such as `context.DeadlineExceeded`, and says why the
  last try failed. If the task may exist all the same, it matches
  `domain.ErrOutcomeUnknown` too, and the same create makes no second task. The error of a
  `Publish` matches it when some of the tasks may exist. The ID of the message comes next
  to it then: a publish with that ID creates the tasks that are missing.
- **`pkg/workerclient`** never gives up while it runs: `Run` returns an error only when
  the server refuses the token or a setting for good. `Config.OnSettled` hears for each
  task whether the server has stored what the handler returned.
- **`pkg/adminclient`** returns an error when none of its addresses answers. It does not
  repeat what would do something twice, such as a run of a schedule.
