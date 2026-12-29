# codeq SDKs

codeq speaks HTTP and gRPC. There is a client library for Go, and it is part of the main
module:

- [`pkg/producerclient`](../pkg/producerclient) creates tasks, waits for their results and
  cancels them. It also publishes messages to topics.
- [`pkg/workerclient`](../pkg/workerclient) claims tasks and runs your function for each of
  them. It keeps their leases while it does.
- [`pkg/adminclient`](../pkg/adminclient) administers a server.

The [README](../README.md#go-sdk) shows how to use them, and
[examples](../examples/README.md) has the programs. The producer and the worker work over
HTTP with every server, and over the gRPC streams if the server
[has opened them](../deploy/config/README.md#streams). The administrator needs HTTP.

A program in another language uses the HTTP API. The
[quick start](../README.md#quick-start) of the README shows its requests, and
[errors](../docs/errors.md), [limits](../docs/limits.md) and
[scopes](../docs/security/scopes.md) have the rules. [The gRPC streams](../docs/streams.md)
are for a client that you generate from the proto files under
[`api/proto`](../api/proto).
