- `codeq admin backup -o <file>` takes a backup of everything a cluster stores
  while it serves tasks, and checks it. `--verify <file>` checks one again later,
  and `-o -` writes to the standard output, for example into a compressor. The
  token needs the scope `codeq:operator`, and one node has to lead every shard.
  The file is not encrypted: it has every payload, every result and the URLs of
  the webhooks. The route behind it is `POST /v1/codeq/admin/cluster/backup`
  ([#785](https://github.com/osvaldoandrade/codeq/issues/785)).
- `codeq-server restore --from <file> --data-dir <dir>` writes the data directory
  of one node from a backup. The node starts alone, or as the first node of a new
  cluster that the others are added to. A cluster can be restored this way after
  it has lost every node, and a single node can become a cluster.
  [docs/recovery.md](https://github.com/osvaldoandrade/codeq/blob/main/docs/recovery.md)
  has the steps and says what comes back. Tasks that finished after the backup run
  again
  ([#785](https://github.com/osvaldoandrade/codeq/issues/785)).
- The Helm chart makes a cluster from a restored volume: the first node begins with it,
  and you add the others. Its
  [README](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#from-a-single-node-to-a-cluster)
  has the commands that turn a single node into a cluster
  ([#785](https://github.com/osvaldoandrade/codeq/issues/785)).
- A directory that was restored has data format 2 until a cluster was formed with
  it, and a server without Raft keeps that format. Releases before v0.8.0 refuse to
  start with it
  ([#785](https://github.com/osvaldoandrade/codeq/issues/785)).
