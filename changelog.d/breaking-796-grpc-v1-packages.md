- The gRPC streams have new names with a version, `codeq.worker.v1.WorkerStream` and
  `codeq.producer.v1.ProducerStream`. Their `.proto` files are under
  [`api/proto`](https://github.com/osvaldoandrade/codeq/tree/main/api/proto). v0.9.0
  still serves the old names, `workerpb.WorkerStream` and `producerpb.ProducerStream`,
  as before, so no client has to change with this upgrade. v1.0.0 removes them. If you
  generated a client from the old files, generate it from the new ones once every node
  runs v0.9.0, because an older server does not know the new names. Three things are
  different there: how a refusal looks, the end of a lease, which is a time and not a
  text, and a node that leads no shard, which ends the stream
  ([the whole list](https://github.com/osvaldoandrade/codeq/blob/main/docs/streams.md#from-the-names-before-v090),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
