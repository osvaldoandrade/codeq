- `codeq install`, the Compose files and the Helm chart open the gRPC streams: workers on
  port 9091 and producers on 9092. The server itself still opens a stream only when it has
  an address for it. With Compose, `CODEQ_WORKER_STREAM_PORT` and
  `CODEQ_PRODUCER_STREAM_PORT` name other ports of the machine. With the chart an upgrade
  adds the ports to your Services, the one of the workers when `config` has
  `workerJwksUrl` or `workerAuthProvider`. A stream without a certificate stays closed
  while HTTP has one, until you name one in `tls.default` or in the block of the stream.
  `config.workerStreamAddr` and `config.producerStreamAddr` open a stream in every case,
  and `""` keeps it closed
  ([streams in the chart](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#streams),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
