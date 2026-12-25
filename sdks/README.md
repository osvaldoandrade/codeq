# codeq SDKs

codeq speaks HTTP and gRPC. There is one client library, for Go, and it is part of
the main module:

- [`pkg/producerclient`](../pkg/producerclient) creates tasks, single or batched,
  over the producer stream.
- [`pkg/workerclient`](../pkg/workerclient) claims tasks and reports how each of
  them ended, over the worker stream. It does not extend a lease while a task
  runs, so its `LeaseSeconds` has to be more than a task takes.

Install:

```bash
go get github.com/osvaldoandrade/codeq/pkg/producerclient \
  github.com/osvaldoandrade/codeq/pkg/workerclient
```

Both streams are off until `producerStreamAddr` and `workerStreamAddr` are set on
the server. The root [README](../README.md#go-sdk) has an example, and the protocol
is in the proto files under [`pkg/api`](../pkg/api).

A program in another language uses the HTTP API. The
[quick start](../README.md#quick-start) of the README shows its requests, and
[errors](../docs/errors.md), [limits](../docs/limits.md) and
[scopes](../docs/security/scopes.md) have the rules.
