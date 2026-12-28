- From v0.9.0 the gRPC services are in versioned packages, `codeq.worker.v1` for
  the worker stream and `codeq.producer.v1` for the producer stream. If you
  generated a client of your own from `workerpb.proto` or `producerpb.proto`, it
  calls `workerpb.WorkerStream` or `producerpb.ProducerStream`. v0.9.0 serves these
  names next to the new ones, so your client keeps working; v1.0.0 removes them.
  There is nothing to do now. Once all your servers run v0.9.0, generate the client
  again from the `.proto` files of that release, and do so before you upgrade to
  v1.0.0. A program that uses the Go clients (`pkg/workerclient`,
  `pkg/producerclient`) has to be built with v0.9.0 or later by then
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
