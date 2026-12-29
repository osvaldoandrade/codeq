# codeq examples

These programs use only the public Go packages. They are built and tested with the
repository.

| Program | What it does |
|---|---|
| [`producer`](producer/main.go) | creates a task and waits for its result |
| [`worker`](worker/main.go) | does the tasks of the producer until it is told to stop |
| [`admin`](admin/main.go) | gives their queue a policy, adds a schedule and gives some of the dead letters another try |
| [`fanout`](fanout/main.go) | publishes an order to a topic with two subscriptions, and runs a worker for each of them |
| [`custom-auth`](custom-auth/main.go) | runs a server with an authentication provider of its own. [custom-auth-plugin.md](custom-auth-plugin.md) explains how a provider is written, registered and selected |

## Run them

Start a server as the [quick start](../README.md#quick-start) says. Its tokens are all
`dev-token`:

```bash
export CODEQ_URL=http://localhost:8080
export CODEQ_ADMIN_TOKEN=dev-token CODEQ_PRODUCER_TOKEN=dev-token CODEQ_WORKER_TOKEN=dev-token
go run ./examples/admin
go run ./examples/worker
```

The worker runs until you press Ctrl-C. Start the producer in another terminal, with the
same variables. It prints `sent: message-1042`:

```bash
go run ./examples/producer
```

The fourth program needs none of the others:

```bash
go run ./examples/fanout
```

```
order-1042 became 2 tasks
billing has seen order 1042 over 12
search has seen order 1042 over 12
```

Each of them warns that the connection is not encrypted, because this server has no
certificate. `Insecure: true` in the `Config` says that this is meant.

## Other languages

There is no client library for them. A program uses the HTTP API, whose requests are in
the [quick start](../README.md#quick-start), or [the gRPC streams](../docs/streams.md)
with a client that you generate from the proto files under
[`api/proto`](../api/proto).
