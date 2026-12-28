- A node that is told to stop hands its work over before it ends. `/readyz` answers
  `503` with the status `draining`, the workers on the streams finish their tasks,
  another node takes the shards over without an election, and for five seconds the
  requests that still arrive are passed on to it. So a rolling restart of a cluster is
  no break for its clients: until now writes failed for one to two seconds each time a
  leader stopped. A single node ends as soon as its workers have finished, also when a
  claim waits. A second `SIGTERM` or Ctrl-C skips every wait but the one for the disk.
  [Stop a node](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#stop-a-node)
  has the steps ([#786](https://github.com/osvaldoandrade/codeq/issues/786)).
- `shutdown.gracePeriodSeconds` (`SHUTDOWN_GRACE_PERIOD_SECONDS`) is how long a server
  takes to stop at most, 30 seconds unless you set it. The workers on the streams have
  15 of them. **Raise it when your tasks on a stream take longer, and look at what stops
  the server:** it has to wait at least five seconds longer than that before it kills it.
  Docker waits for 10 seconds unless you say otherwise. The compose files of codeQ now set
  `stop_grace_period: 40s`, and the Helm chart refuses a `terminationGracePeriodSeconds`
  that is too small. Add the setting to a configuration file only for v0.8.0 or later: an
  older server refuses to start with a key that it does not know
  ([#786](https://github.com/osvaldoandrade/codeq/issues/786)).
- A write over HTTP waits for up to two seconds for the next leader of its shard before
  it is answered `503` `leader_unavailable`. That covers most elections after a node was
  lost too. A cluster that has lost its quorum refuses every write two seconds later
  than before ([#786](https://github.com/osvaldoandrade/codeq/issues/786)).
- The gRPC streams have a new event, `Drain`: the node wants the client to leave, because
  it stops or was removed from the cluster. `Run` of the Go client for workers lets the
  handlers finish, reports their results and returns `workerclient.ErrDraining`.
  `Produce` returns `producerclient.ErrDraining` for a task that it has not sent. Connect
  again after either. A client of v0.7.0 logs a warning about an event that it does not
  know, and its last results are stored as well. The producers leave after the workers.
  One of v0.7.0 goes on creating, and loses its stream five seconds after they have left
  ([#786](https://github.com/osvaldoandrade/codeq/issues/786)).
