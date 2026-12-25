- The static-ring cluster mode is removed. `cluster.enabled` selected a
  consistent-hash ring of nodes with static membership and no replication.
  A server now refuses to start, and names the setting, when its
  configuration file has a top-level `cluster` key (whatever it contains,
  `enabled: false` included) or when its environment sets `CLUSTER_ENABLED`,
  `CLUSTER_SELF_ID`, `CLUSTER_GRPC_ADDR` or `CLUSTER_NODES` to a non-empty
  value. Delete the key and the variables. If you ran the mode, move to Raft
  (the `raft.*` keys; `deploy/docker-compose/raft-cluster` is a working
  three-node example) or to a single node. There is no conversion in place,
  because each ring node holds only the tasks whose IDs it owns: start the
  new deployment empty, send producers to it, keep workers on the old nodes
  until their queues are empty, then stop the old nodes.
  `deploy/docker-compose/cluster` is gone
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).
- The configuration keys `sharding`, `redisAddr` and `redisPassword` are
  removed. The server decoded them and used none of them. A configuration
  file that still has one of them at the top level refuses to start; delete
  the key. A node is split into Pebble shards with `numShards` in
  `persistenceConfig`, which is unchanged
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).
- `codeq migrate-shards` and the `--redis-addr` flag of `codeq install` are
  removed. The command only returned an error and the flag was ignored. Both
  are errors now; take them out of your scripts
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).
- The Go packages `pkg/app`, `pkg/persistence`, `pkg/persistence/memory` and
  `pkg/persistence/persistencetest` are removed, and with them
  `domain.ShardSupplier`, `config.ClusterConfig`, `config.ClusterNodeSpec`,
  `config.ShardingConfig`, `config.ShardBackendConfig` and the
  `config.Config` fields `Cluster`, `Sharding`, `RedisAddr` and
  `RedisPassword`. A program that used `pkg/app` to build a server with its
  own authentication provider calls the new `pkg/server.Run` instead, with
  `server.WithProducerValidator` and `server.WithWorkerValidator` or with a
  provider registered through `auth.RegisterProvider`;
  `examples/custom-auth` is a complete program. `pkg/server` runs the HTTP
  server and the shutdown itself and does not expose the application, its
  gin engine or its services. Nothing replaces `pkg/persistence`: the server
  persists on Pebble and reads no storage registry
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).
- `config.LoadConfig` and `config.LoadConfigOptional` return a
  `*config.RemovedKeyError` for each removed setting they find. It carries
  the setting, the release that removed it and what replaces it
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).
- With the cluster mode gone, concurrent creates that share an
  `idempotencyKey` produce one task in every mode. The single-node and Raft
  cases were already fixed; the ring was the last one
  ([#734](https://github.com/osvaldoandrade/codeq/issues/734)).
