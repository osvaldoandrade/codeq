# codeq Examples

This directory hosts long-form examples that complement the per-feature
documentation under [`docs/`](../docs/).

## Contents

- [`custom-auth/`](custom-auth) — a server binary with its own
  authentication provider compiled in. It calls `pkg/server.Main`, uses only
  the public packages, and is built and tested with the repository.
- [`custom-auth-plugin.md`](custom-auth-plugin.md) — walk-through of that
  program: how a provider is written, registered and selected.

## Where the runnable examples went

Framework-specific integration examples for languages other than Go
were removed when codeq dropped non-Go SDKs. The supported client path
is now:

- The Go SDK in [`pkg/producerclient`](../pkg/producerclient) and
  [`pkg/workerclient`](../pkg/workerclient) for programs in Go. The
  [README](../README.md#go-sdk) shows a producer and the handler of a worker.
- The HTTP API for everything else (any language with an HTTP client). The
  [quick start](../README.md#quick-start) shows its requests.
- [The gRPC streams](../docs/streams.md), for a client you generate from the proto
  files under [`api/proto`](../api/proto).
