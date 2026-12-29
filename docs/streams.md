# The gRPC streams

A worker or a producer that has much to do opens one gRPC stream and sends its messages
there, without a request for each task. The server checks its token once, when the
stream opens, and a worker gets a task as soon as there is one.

A stream has every operation that a worker or a producer has over HTTP, with the same
limits, scopes and error codes. Three things need HTTP: to read a task or its result, to
submit a result with artifacts, and to work with a binding-scoped token, which opens no
stream.

`codeq install`, the Compose files and the Helm chart open both streams. A server with a
configuration of your own opens each one when it has an address for it
([settings](../deploy/config/README.md#streams)). In Go, `pkg/workerclient` and
`pkg/producerclient` speak the protocol for you ([Go SDK](../README.md#go-sdk)). This
page is for whoever writes a client in another language, or has one from before v0.9.0.

## The two services

| For | Service | Usual port | Messages |
|---|---|---|---|
| Workers | `codeq.worker.v1.WorkerStream` | 9091 | [`worker.proto`](../api/proto/codeq/worker/v1/worker.proto) |
| Producers | `codeq.producer.v1.ProducerStream` | 9092 | [`producer.proto`](../api/proto/codeq/producer/v1/producer.proto) |

Each has one method, `Stream`, in which both sides send messages until one of them ends
it. Generate your client from the two files. They say what every message and field does.

A release adds messages and fields to them, and changes none that is there
([compatibility](compatibility.md#the-grpc-streams)). So a client ignores an event and a
field that it does not know.

The ports also answer the health checks of gRPC and have its reflection
([README](../README.md#architecture)).

## Try it

`grpcurl` learns the messages from the server. This opens a worker stream to a server on
your machine:

```bash
grpcurl -plaintext -d @ localhost:9091 codeq.worker.v1.WorkerStream/Stream
```

It sends each message that you type, and prints what the server answers: a `helloAck`,
and then a task as soon as there is one. `dev-token` is the token of the
[quick start](../README.md#quick-start).

```json
{"hello": {"token": "dev-token", "workerId": "try-it"}}
{"ready": {"commands": ["GENERATE_MASTER"]}}
```

End the task with its ID. `payload` and `resultJson` are bytes, which `grpcurl` reads and
prints in base64; this one is `{"ok":true}`.

```json
{"result": {"taskId": "<id>", "status": "COMPLETED", "resultJson": "eyJvayI6dHJ1ZX0="}}
```

The other service, `codeq.producer.v1.ProducerStream/Stream` on `localhost:9092`, takes
the tasks:

```json
{"hello": {"token": "dev-token"}}
{"create": {"seq": 1, "taskId": "j-123", "command": "GENERATE_MASTER", "payload": "eyJqb2JJZCI6ImotMTIzIn0="}}
```

## What a worker does

1. It sends `Hello` with its token and a `worker_id` that no other process has, such as
   the name of its host or pod. Its leases belong to that name.
2. It sends a `Ready` for each task that it has room for. The server keeps a `Ready`
   until it has a task for it, so the worker sends it once and waits.
3. While it works it sends a `Heartbeat` for each task, well before the lease ends. The
   lease lasts from `claimed_at` to `lease_until` of the task, and the ack of the
   `Heartbeat` says when it ends from then on.
4. It ends the task with `Result`, `Nack`, `Defer` or `Abandon`. The outcome is stored
   when the ack says `ok`. Then it sends the next `Ready`.

When a `TaskCancel` comes, or the ack of a `Heartbeat` has `cancel_requested`, somebody
has [asked to cancel](../README.md#cancel-a-task) the task. The worker stops its work and
sends a `Result` with the status `CANCELLED`.

## What a producer does

1. It sends `Hello` with its token. All its tasks belong to the tenant of the token.
2. It sends `CreateTask`, or several in a `CreateTaskBatch`, without waiting for the
   answers. With `Publish` it gives a message to
   [the subscriptions of a topic](subscriptions.md#on-the-producer-stream). Each create
   and each publish has a number, `seq`, that no other one on the stream has.
3. The `CreateAck` or `PublishAck` with the same `seq` says that everything is stored.

Give each task a `task_id` or an `idempotency_key`, and each message that you publish a
`message_id`. Without one you cannot safely repeat what got no answer: the task may
exist.

## Answers

Every message gets one answer, and the answers come in any order. Read while you send:
the server takes no more messages from a client that does not read
([limits](limits.md#on-the-streams)).

A message that the server does not do is answered with a `Refusal`. It has a code, a text
and, when the reason passes by itself, the time to wait. [Errors](errors.md#streams)
has the codes and what to do after each.

## When a stream ends

A stream can end at any time, because the network breaks or a node stops. The client
opens another one and goes on:

- A worker says the same `worker_id` in `Hello`. It holds its tasks until their leases
  end, so it goes on with them and reports them on the new stream. It sends again what got
  no answer. When a `Result` then gets `task_not_in_progress`, the first one has most
  likely been stored.
- A producer sends the creates again that got no answer, with the same `task_id` or
  `idempotency_key`. The ack has the ID of the task, whether it is new or not. It repeats
  a publish with the same `message_id`.

After `UNAVAILABLE`, open the new stream on a new connection. A stream on the old one
comes to the same node again, and a node that was removed from its cluster refuses it for
as long as it runs. In the gRPC libraries a connection belongs to a channel: close the
channel and make another one.

Wait before you connect to the same node again, and longer each time.

A client that waits says nothing, so it does not notice that the network to its node is
gone. Let your gRPC library send pings (keepalive), one in 30 seconds for example. The
server takes [one in 5 seconds](limits.md#limits-without-a-setting) at most.

### In a cluster

The node that leads a shard hands out its tasks and stores new ones, and
[one node normally leads all of them](dispatch-limits.md#shards-and-nodes). Give a client
the addresses of all nodes. It learns in two ways that it should go to another one:

- **`ServerError` with the code `not_leader`.** The node leads no shard. This comes in
  place of a `HelloAck`, or later when another node has taken over, and the stream ends.
  `leader_addr` is the address at which the leader takes the same kind of stream. Go
  there at once. If the field is empty or nobody answers there, try the other nodes.
- **`Drain`.** The node stops soon, or it has left the cluster. It gives a worker no more
  tasks, and takes and answers everything else for up to `grace_seconds`. A worker
  finishes its tasks and reports them on this stream: while the node leads, no other one
  can store the results. A producer hears of a stop when the workers have left, and goes
  on creating until then. It has a few seconds from there. Close your side when the last
  ack has come, and open a stream to another node. The others answer `not_leader` until
  one of them has taken over, which is soon after the last stream has ended. When
  `leader_addr` is not empty, that node leads already: go there at once, and report the
  tasks there.

  A worker with long tasks need not hold up the node until they are done. If its leases
  last for half a minute longer than `grace_seconds`, after one more `Heartbeat` if need
  be, it can close its side at once and report the tasks to the next leader.

## From the names before v0.9.0

Before v0.9.0 the services were `workerpb.WorkerStream` and `producerpb.ProducerStream`.
From v1.0.0 on the server does not have them any more, and ends a stream that a client
opens by one of these names with `UNIMPLEMENTED`. v0.9.0 is the one release that has both
names. So change your clients while your servers run it:

1. Upgrade every node to v0.9.0. An older one does not know the new names.
2. Build the programs that use the Go clients with v0.9.0 or later. Generate every other
   client from the two files above, and change what is different.
3. The log of v0.9.0 says who is left: the warning `codeq_deprecated_stream` comes once
   per start for each tenant with a client that opens a stream by an old name. When it
   does not come any more, upgrade the servers to v1.0.0.

This is different:

| Before | In v1 |
|---|---|
| `code` and `error_message` in an ack | `refusal`, with `code`, `message` and `retry_after`. The text does not start with the code. |
| `code` and `message` in `ServerError` | `refusal`, as in an ack |
| A refused `Ready` is answered with a `ServerError` | It is answered with a `ReadyRefused` |
| A message for which the token has no scope is answered with a `ServerError` | It is refused in its own ack |
| `dlq` in the ack of a nack or a defer | `status`, which is `dlq` in that case and says what became of the task in the others |
| `lease_until` of a task is a text | It is a `Timestamp` |
| A node that leads no shard lets a worker wait and refuses creates with `leader_unavailable` | It sends `not_leader` and ends the stream, see above |
| `worker_id` is any text | It is empty or has 1 to 255 printable ASCII characters. Any other ends the stream with `INVALID_ARGUMENT` |
| A valid token that lacks `eventTypes`, a scope or a subject ends the stream with `UNAUTHENTICATED` | It ends with `PERMISSION_DENIED`, and the text says what is missing |

Everything else has kept its name and its meaning. With v0.9.0 clients of both kinds can
work on the same queues, so you can change one after the other. A worker that keeps its
`worker_id` keeps its tasks.
