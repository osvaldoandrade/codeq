- The gRPC streams are gone under the names that they had before v0.9.0,
  `workerpb.WorkerStream` and `producerpb.ProducerStream`. A worker that opens a stream by
  one of them gets the status `UNIMPLEMENTED` and no tasks, and a producer cannot create
  any. Look for the warning `codeq_deprecated_stream` in the log of v0.9.0 before you
  upgrade: it comes once per start for each tenant that has such a client. These have one
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)):
  - A program that was built with `pkg/workerclient` or `pkg/producerclient` of v0.8.0 or
    older. Build it with v0.9.0 or later.
  - A program that was built with those of v0.9.0 and calls `Connect` of
    `pkg/producerclient`. Call `Produce` on the `Client` instead.
  - A client that was generated from `workerpb.proto` or `producerpb.proto`. Generate it
    from the files in
    [`api/proto`](https://github.com/osvaldoandrade/codeq/tree/main/api/proto), and change
    [what is different](https://github.com/osvaldoandrade/codeq/blob/main/docs/streams.md#from-the-names-before-v090).

  The Go packages `pkg/api/workerpb` and `pkg/api/producerpb` are gone as well. Import
  `pkg/api/codeq/worker/v1` and `pkg/api/codeq/producer/v1`.
