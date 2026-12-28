- A worker and a producer can do on their gRPC stream what they can do over HTTP, with the
  names of v1. A worker reports the progress of a task, and gets the last one with the
  task and the time of its claim. The answer to a heartbeat has the new end of the lease.
  A producer cancels a task. A refusal says how long to wait when the reason passes by
  itself
  ([the streams](https://github.com/osvaldoandrade/codeq/blob/main/docs/streams.md),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- In a Raft cluster a node that leads no shard ends a stream of v1 with the code
  `not_leader`, and names the address at which the leader takes streams. It knows the host
  from `raft.peerHTTPAddrs` and the port from `GET /version` of the leader. If your clients
  reach the nodes in another way, tell each node its address for them with
  `workerStreamAdvertiseAddr` and `producerStreamAdvertiseAddr`
  (`WORKER_STREAM_ADVERTISE_ADDR`, `PRODUCER_STREAM_ADVERTISE_ADDR`). Set the two on a node
  once it runs v0.9.0, and take them out before it goes back: an older server refuses to
  start with a key that it does not know
  ([settings](https://github.com/osvaldoandrade/codeq/blob/main/deploy/config/README.md#streams),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- The ports of the streams answer the health checks of gRPC and have its reflection, so
  `grpc_health_probe` and `grpcurl` work there. Neither needs a token. The probe of a pod
  has to ask without the name of a service: a stream is `SERVING` only on a node that leads
  a shard ([health](https://github.com/osvaldoandrade/codeq/blob/main/README.md#architecture),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
