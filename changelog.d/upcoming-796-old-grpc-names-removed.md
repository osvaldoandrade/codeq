- v1.0.0 removes the old names of the gRPC streams, `workerpb.WorkerStream` and
  `producerpb.ProducerStream`, and the Go packages `pkg/api/workerpb` and
  `pkg/api/producerpb`. Before you upgrade to it, build the programs that use
  `pkg/workerclient` or `pkg/producerclient` with v0.9.0 or later, and generate every other
  client from the `.proto` files of v1. Go tools report an import of the two packages as
  deprecated. A server of v0.9.0 says which clients are left: it logs the warning
  `codeq_deprecated_stream` once per start for each tenant with a client that uses an old
  name
  ([how to change a client](https://github.com/osvaldoandrade/codeq/blob/main/docs/streams.md#from-the-names-before-v090),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
