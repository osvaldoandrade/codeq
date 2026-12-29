# codeQ Helm chart

Installs codeQ as a StatefulSet: a single node, or a Raft cluster of three or
five. codeQ keeps its tasks on the disks of its nodes, so nothing else is
installed with it.

From v0.8.0 on every release of codeQ publishes the chart as
`oci://ghcr.io/osvaldoandrade/charts/codeq`. The two have one version: the chart
`x.y.z` runs the server `x.y.z`. It needs Kubernetes 1.23 and Helm 3.8, or later
ones. [Verifying a release](../../docs/security/verifying-a-release.md) says how to
check who built it.

- [Install](#install)
- [Configuration](#configuration), [tokens](#tokens), [streams](#streams) and
  [TLS](#tls)
- [Forming the cluster](#forming-the-cluster), [its members](#members-of-the-cluster)
  and [scaling it](#scaling-a-cluster)
- [Upgrades](#upgrades), and [moving from the chart of v0.7.0](#moving-from-the-chart-of-v070)
- [From a single node to a cluster](#from-a-single-node-to-a-cluster)
- [Volumes](#volumes): [a lost volume](#a-lost-volume), [more disk](#more-disk),
  [volumes for artifacts](#volumes-for-artifacts), uninstalling
- [Metrics and network policy](#metrics-and-network-policy)

## Install

A single node, with your values in `my-values.yaml`. All that has to be in it is who
signs the [tokens](#tokens) of your producers:

```bash
helm install codeq oci://ghcr.io/osvaldoandrade/charts/codeq --version x.y.z \
  --namespace codeq --create-namespace -f my-values.yaml
kubectl rollout status statefulset/codeq --namespace codeq
```

For a cluster of three nodes, begin with `values-raft.yaml`, which is part of the
chart:

```bash
helm pull oci://ghcr.io/osvaldoandrade/charts/codeq --version x.y.z --untar
cp codeq/values-raft.yaml my-values.yaml
```

Its nodes replicate in plaintext, and the file says that this is meant
(`config.raft.allowInsecure: true`). Decide before you install whether it is:
[TLS](#tls) has the other way, and what the chart does with a cluster that has
neither.

| `replicaCount` | Goes on while |
| --- | --- |
| `1`, the default | its pod runs. A restart or an upgrade is a pause. |
| `3` | one node is down |
| `5` | two nodes are down |

Every node of a cluster holds all the tasks and needs the disk for them. More
nodes make a cluster safer, not faster. The chart accepts no other number.

`codeq install --target kubernetes` asks a few questions and writes the values and
the `helm` command. In a checkout of the repository, `./helm/codeq` is the chart.

### Names

The objects have the name of the release if it has `codeq` in it, and
`<release>-codeq` otherwise. `fullnameOverride` gives them another one. Choose
before you install: the volumes have the name too. For a release called `codeq`:

| Object | What it is for |
| --- | --- |
| Service `codeq` | Clients: HTTP on `service.port`, 80, and the streams on 9091 for workers and 9092 for producers |
| Service `codeq-headless` | One certain node: `codeq-0.codeq-headless.<namespace>.svc`. The nodes find each other this way, before they are ready |
| StatefulSet `codeq` | The pods `codeq-0`, `codeq-1` and so on |
| ConfigMap `codeq-config` | The configuration file of each pod |
| Secret `codeq-secrets` | The settings under `secrets`, if you set one |

## Configuration

`config` is the configuration file of the server, and any setting of
[`codeq.example.yml`](../../deploy/config/codeq.example.yml) can be in it. The
chart adds the path of the volume and, in a cluster, who the nodes are. A change
restarts the pods, one at a time. A variable in `extraEnv` wins over the file.

The server refuses to start with a setting it does not know. To find out before
you install, give it the file the chart would write for a pod:

```bash
helm template codeq oci://ghcr.io/osvaldoandrade/charts/codeq --version x.y.z \
  -f my-values.yaml --show-only templates/configmap.yaml \
  | yq '.data["codeq-0.yaml"]' > codeq.yml
CODEQ_CONFIG_PATH=./codeq.yml codeq-server --validate
```

- Secrets do not belong in `config`, which ends up in a ConfigMap. Set them under
  `secrets`, or keep them in a Secret of your own and name it in
  `secrets.existingSecret`; `values.yaml` lists its keys. The check above does not
  see them: set their variables for it too, such as `WEBHOOK_HMAC_SECRET`.
- `config.env` is `dev`. With `prod` the server refuses to start without
  `config.workerJwksUrl`, `config.workerIssuer` and `secrets.webhookHmacSecret`.
- The server posts webhooks to public addresses only. For receivers in the
  Kubernetes cluster, set `config.webhooks.allowedHosts`, for example to
  `["*.svc.cluster.local"]`.
- With several shards (`config.persistenceConfig.numShards`), set no CPU limit under
  `resources`, or one well above their number. Under a limit the server has about as
  many threads as the limit has processors, and nothing else runs while all of them
  [wait for the disk](../../docs/performance.md#with-a-cpu-limit).

### Tokens

Producers and workers present tokens that your identity provider signs:

```yaml
config:
  identityJwksUrl: https://issuer.example.com/.well-known/jwks.json
  identityIssuer: https://issuer.example.com
  workerJwksUrl: https://issuer.example.com/.well-known/jwks.json
  workerIssuer: https://issuer.example.com
```

The chart installs nothing until it knows who signs those of the producers. Without the
settings of the workers the server starts and takes no worker. The tokens of producers
have to be for `config.identityAudience`, which is `codeq-producer` unless you change it,
and those of workers for `config.workerAudience`, `codeq-worker`.

To try codeQ without an identity provider, give it two fixed tokens. Anyone who has
them can use the queues, so do not do this where it matters:

```yaml
config:
  producerAuthProvider: static
  workerAuthProvider: static
secrets:
  producerAuthConfig:
    token: a-long-random-string
    subject: producer
    raw: {tenantId: acme}
  workerAuthConfig:
    token: another-long-random-string
    subject: worker
    raw: {tenantId: acme}
    eventTypes: ["*"]
    scopes: ["codeq:claim", "codeq:heartbeat", "codeq:abandon", "codeq:nack", "codeq:result"]
```

### Streams

The [gRPC streams](https://github.com/osvaldoandrade/codeq/blob/main/docs/streams.md) of
producers are open on port 9092, and those of workers on 9091 once `config` has
`workerJwksUrl` or `workerAuthProvider`: the server does not start with a stream that has
no way to check a token. If you give it one with a variable in `extraEnv`, which the chart
does not see, set `config.workerStreamAddr: ":9091"` too.

A stream without a certificate stays closed while HTTP has one, because tokens would go
over it in plaintext. A certificate in `tls.default`, or in `tls.workerStream` and
`tls.producerStream`, opens it.

`config.workerStreamAddr` and `config.producerStreamAddr` open a stream at another address,
with a certificate or without, and `""` keeps it closed. The Services and the pods get
their ports from there.

In a cluster the node that leads takes the streams. Open one through the Service `codeq`.
A node that does not lead ends it with `not_leader` and names the address of the leader,
such as `codeq-1.codeq-headless.codeq.svc:9091`. Clients outside Kubernetes cannot go
there. Give them a load balancer that asks each node for its
[gRPC health](https://github.com/osvaldoandrade/codeq/blob/main/README.md#architecture)
with the name of the stream, such as `codeq.worker.v1.WorkerStream`: only the node that
leads answers `SERVING`.

Over HTTP any node will do: it passes a request on to the leader. With a higher
`config.persistenceConfig.numShards` the shards can have different leaders for some
seconds after a node has failed or was replaced. A node then serves claims and batches
only for the shards it leads, and answers `503` if it leads none.
[One node leads them all again](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#one-leader-for-every-shard)
soon after, unless `config.raft.keepLeadersTogether` is `false`. With that setting,
let an HTTP worker ask every node too.

### Web console

`config.console.enabled: true` serves the [web console](../../docs/console.md) at
`/console/`, on the port of the API. A server before v0.9.0 does not start with this
setting: set it once every pod runs v0.9.0, and take it out before a pod goes back.

The ingress forwards only the paths in `ingress.hosts`. Add `/console` there to reach
the console from outside Kubernetes, or go around the ingress:

```bash
kubectl port-forward service/codeq 8080:80
```

### TLS

Everything is plaintext until a listener has a certificate:

```yaml
tls:
  default:                    # HTTP and the streams
    secretName: codeq-tls
  raft:                       # the nodes among themselves
    secretName: codeq-raft-tls
    mode: strict
```

Each Secret has the certificate in `tls.crt`, its key in `tls.key` and the CA in
`ca.crt`. `kubectl create secret tls` has no place for the last one, so:

```bash
kubectl create secret generic codeq-raft-tls --from-file=tls.crt --from-file=tls.key --from-file=ca.crt
```

`http`, `workerStream` and `producerStream` can have a block of their own. A block
takes every setting that the block of its name has in the configuration of the
server, such as `clientAuth`;
[docs/security/transport.md](../../docs/security/transport.md) explains them. Put
them here and not into `config`, which the chart refuses, or into variables in
`extraEnv`, which it does not see: its probes would go on without TLS.

- **Names.** The certificate for HTTP and for the streams has to be good for the
  names in use: `codeq.<namespace>.svc`, and `*.codeq-headless.<namespace>.svc`,
  where the nodes of a cluster call each other. The names in the one for `raft` do
  not matter.
- **The CA of the nodes signs nothing else.** Whoever has a certificate of it can be
  a node, and a node reads and writes everything.
- **HTTP.** The probes, the nodes and the `ServiceMonitor` follow the listener and
  use HTTPS. Clients need `https://`; set `service.port: 443` if they should not
  have to name a port. An ingress controller has to use TLS too, for ingress-nginx
  with the annotation `nginx.ingress.kubernetes.io/backend-protocol: "HTTPS"`.
- **Certificates of clients.** The kubelet has none for its probes, so the chart
  refuses `clientAuth: require` for HTTP. Use `request`: it checks the certificate
  of every client that has one. The streams can use `require`. If another CA signs
  the certificates of your clients, mount it with `extraVolumes` and
  `extraVolumeMounts` and name the file in `clientCAFile`.
- **New certificates.** Change the Secret. Kubernetes can take two minutes to update
  the files, and the server takes them over without a restart.

Without a `mode` for `raft` the nodes of a cluster replicate in plaintext, on port
7000, which every pod in Kubernetes can reach. **The server does not start like
that, and the chart refuses to install or upgrade such a cluster**: it names both
ways out and changes nothing. Give the nodes certificates, as above. Or, if
something else keeps everyone but the nodes from the port, such as a service mesh or
[`networkPolicy.enabled`](#metrics-and-network-policy) with a network plugin that
enforces it, say that plaintext is meant with `config.raft.allowInsecure: true`,
as `values-raft.yaml` does. The chart sets neither by itself, and it sees neither
`RAFT_ALLOW_INSECURE` nor `TLS_RAFT_MODE` in `extraEnv`: put them into the values. A
single node has no such port.

When cert-manager runs in Kubernetes it can write the Secrets, with the names from
above in the certificates:

```yaml
tls:
  default:
    secretName: codeq-tls
  raft:
    secretName: codeq-raft-tls
    mode: strict
  certManager:
    enabled: true
    issuerRef:
      name: company-ca
      kind: ClusterIssuer
    raftIssuerRef:                        # signs for the nodes and for nobody else
      name: codeq-nodes-ca
    dnsNames: [codeq.example.com]         # for clients outside Kubernetes
```

### TLS in a cluster that runs

A node that speaks only plaintext and one that speaks only TLS do not understand
each other. So a cluster goes from one to the other in three upgrades, and works on
during each of them. Before the next one, wait until all pods are replaced, with
`kubectl rollout status statefulset/codeq`:

1. `tls.raft` gets the `secretName` and `mode: permissive`. The nodes take both, and
   still open plaintext.
2. `dialTLS: true` comes in. The nodes open TLS.
3. `mode: strict`, and `dialTLS` goes out. The nodes take nothing but TLS.
   `config.raft.allowInsecure` can go out too.

The way back is the same in the other direction. The chart refuses an upgrade that
leaves a step out.

A certificate for HTTP comes in one upgrade. While it lasts, a node cannot pass a
write on to a leader on the other side of the change and answers `503`
`leader_unavailable`, and the clients have to change to `https://` with the pods. So
choose a quiet time.

## Forming the cluster

The nodes become a cluster by themselves the first time they start, with as many
members as `replicaCount` says. `codeq-0` forms it when each of the others has
answered that its volume is empty too. So one pod that cannot start holds up all of
them, and the log of `codeq-0` names it.

When the first install fails, correct the values, run `helm upgrade`, and delete the
pods. They come back with the new values, all of them together. Kubernetes alone may
replace only one and wait for it, and a node is not ready without the others. Without
`--wait=false`, kubectl can take a new pod for the old one of that name, and wait for
ever.

```bash
kubectl delete pod --selector app.kubernetes.io/instance=codeq --wait=false
```

A node that loses its volume later waits until you [add it again](#a-lost-volume). If
all of them lose their volumes they form a new cluster, without your tasks:
[restore a backup](../../docs/recovery.md#in-kubernetes).

## Members of the cluster

Kubernetes says which pods run, and the cluster knows its members: the nodes whose
votes make a majority. After the cluster has formed, only the command
[`codeq cluster`](../../docs/cluster-operations.md) changes them. A pod that starts
does not become a member by itself, and one that is gone stays one.

The command needs a token with the [scope](../../docs/security/scopes.md)
`codeq:operator`; a fixed token gets it with `scopes: ["codeq:operator"]` in
`secrets.producerAuthConfig`. Every node takes the request:

```bash
kubectl port-forward service/codeq 8080:80 --namespace codeq &
export CODEQ_BASE_URL=http://localhost:8080 CODEQ_PRODUCER_TOKEN=...
codeq cluster members
```

A node that is not a member does not serve and is not ready. It says so in its log,
with the command that adds it.

## Scaling a cluster

The commands are for a release called `codeq` in the namespace `codeq`. Change the
number of nodes in an upgrade of its own, while all of them are ready.

**From three to five.** Upgrade with `replicaCount: 5`, and without `--wait`, which
would wait for the new nodes while they wait for you. Then add them. Helm prints the
commands with the names of your release, and each new node has its own in its log:

```bash
codeq cluster add codeq-3 --raft-addr codeq-3.codeq-headless.codeq.svc:7000 --http-addr http://codeq-3.codeq-headless.codeq.svc:8080
codeq cluster add codeq-4 --raft-addr codeq-4.codeq-headless.codeq.svc:7000 --http-addr http://codeq-4.codeq-headless.codeq.svc:8080
```

Each one ends when the node has all the tasks and a vote.

**From five to three.** The pods with the highest numbers go, so take these nodes
out of the cluster first. A removed node ends at once when its pod is stopped, so the
last command waits until the Service sends it no more requests, about 15 seconds:

```bash
codeq cluster remove codeq-4
codeq cluster remove codeq-3
kubectl wait pod codeq-4 codeq-3 --for=condition=Ready=false --timeout=1m
```

Until then a removed node still gets requests, and refuses them with `503`
`leader_unavailable`. Nothing was written, and
[clients send them again](../../docs/errors.md#which-requests-to-send-again). Then
upgrade with `replicaCount: 3`.

The chart cannot see whether you removed the nodes. If you forget it, the cluster still
counts five, and the three that are left are just the majority: writes stop whenever
one of them restarts. `codeq cluster remove` still works while all three run. If one of
them does not come back, upgrade with `replicaCount: 5` again; the volumes of the
nodes that went are still there.

Delete the claims of nodes that you do not want back. One that comes back with its
old volume has to be added like a new one.

## Upgrades

```bash
helm upgrade codeq oci://ghcr.io/osvaldoandrade/charts/codeq --version x.y.z \
  --namespace codeq -f my-values.yaml
```

The pods are replaced one at a time, each after the one before it is ready. A pod of
v0.8.0 or later [hands its work over](../../docs/cluster-operations.md#stop-a-node)
before it ends: a write waits for a moment, and the workers on the streams go on with
the next leader. A single node does not answer until its new pod is ready.

If workers without the Go client of v0.9.0 need more than 15 seconds for a task on a
stream, raise `config.shutdown.gracePeriodSeconds`
([how long a stop takes](../../docs/cluster-operations.md#how-long-a-stop-takes)), and
`terminationGracePeriodSeconds` with it. The chart refuses an upgrade in which Kubernetes
would kill a pod too early.

A pod of a cluster is ready when it has caught up with the others. Until then
Kubernetes does not replace the next one, and the log of the pod says once a minute how
many entries it is behind. Under load that can take minutes, or not come to an end:
[what to do then](../../docs/upgrading.md#when-a-new-node-does-not-catch-up). With
`helm upgrade --wait`, choose a `--timeout` that is long enough.

- Read [UPGRADING.md](../../UPGRADING.md) first, and
  [docs/upgrading.md](../../docs/upgrading.md) for how far you can go at once and
  until when you can go back. `RAFT_MAX_CLUSTER_VERSION`, which keeps the way back
  open, goes into `extraEnv`. The way back is `helm rollback`.
- A cluster from the chart of v0.8.0 whose values have neither `tls.raft.mode` nor
  `config.raft.allowInsecure` is refused: its nodes replicate in plaintext, and
  the server of v0.9.0 does not start like that. The upgrade changes nothing, and
  the cluster goes on. Add one of the two to your values, as [TLS](#tls) says,
  and upgrade again.
- Give your values with `-f`. `--reuse-values` goes on with the defaults of the
  chart that you had. A new chart can need values it did not have, and refuse
  one that is gone.
- The chart looks at what is installed and refuses an upgrade that would lose tasks.
  Whoever runs Helm has to be allowed to list Deployments, StatefulSets, Pods and
  volume claims in the namespace. The role `edit` of Kubernetes is enough. A tool that
  renders the chart without asking Kubernetes, such as Argo CD, gets no such check:
  read the notes of the release, and do the steps yourself.

### Moving from the chart of v0.7.0

Up to v0.7.0 the chart installed a Deployment. This one goes on with its volume,
so the tasks stay, but the old server has to be down before the new one starts:
only one can have the store open. Clients get no answer in between. The upgrade
is refused, and changes nothing, while the old server runs and when the new one
would not find the volume.

The commands are for a release called `codeq` in the current namespace.

1. Run v0.7.0 first; no release can be left out. If you got there with `image.tag`
   and an older chart, tell Helm to keep the volume, as the chart of v0.7.0 does:

   ```bash
   kubectl annotate pvc codeq-pebble helm.sh/resource-policy=keep
   ```

2. Go through `my-values.yaml`:
   - Delete `image.tag`, or it keeps the old server. Without it the chart runs the
     server it was published with.
   - Delete `autoscaling`, and set `replicaCount: 1`. A single node cannot become a
     cluster by an upgrade; see
     [the next section](#from-a-single-node-to-a-cluster).
   - Delete `secrets.enabled` and `service.targetPort`. A secret is used when it is
     set, and the port is `config.port`.
   - Delete `config.subscriptionMinIntervalSeconds` and
     `config.subscriptionCleanupIntervalSeconds`, which the values of the old chart
     had. The server does not start with either.
   - Add `fullnameOverride: codeq` if the release has another name. The old chart
     called its objects `codeq` whatever the release was called.
   - To be able to go back, hold the
     [cluster version](../../docs/upgrading.md#a-node-without-raft) at the one of
     v0.7.0. Remove this once you know that you stay:

     ```yaml
     extraEnv:
       - name: RAFT_MAX_CLUSTER_VERSION
         value: "2"
     ```

3. Stop the old server, and wait until it has closed its store:

   ```bash
   kubectl scale deployment codeq --replicas=0
   kubectl wait pod --for=delete --selector app.kubernetes.io/instance=codeq --timeout=2m
   ```

4. Upgrade:

   ```bash
   helm upgrade codeq oci://ghcr.io/osvaldoandrade/charts/codeq --version x.y.z -f my-values.yaml
   kubectl rollout status statefulset/codeq --timeout=10m
   ```

   If it fails halfway, correct the values and run it again.

The way back is the same in the other direction. `helm history codeq` shows the last
revision that had the old chart, here `1`:

```bash
kubectl scale statefulset codeq --replicas=0
kubectl wait pod --for=delete --selector app.kubernetes.io/instance=codeq --timeout=2m
helm rollback codeq 1
kubectl rollout status deployment/codeq --timeout=10m
```

## From a single node to a cluster

The chart refuses to turn one into the other: a cluster does not take over the tasks
of a single node by itself. A backup does it. It becomes the first node of the
cluster, and the others get everything from that one. The cluster is a second
release, so the single node and its volume stay until you delete them. Here the two
are called `codeq` and `codeq-cluster`, in the namespace `codeq`.

1. Stop the producers, or let them wait: what is created after the backup stays
   behind. Take the backup, with a token that has the
   [scope](../../docs/security/scopes.md) `codeq:operator`, and stop the node:

   ```bash
   kubectl port-forward service/codeq 8080:80 &
   export CODEQ_BASE_URL=http://localhost:8080 CODEQ_PRODUCER_TOKEN=...
   codeq admin backup -o codeq.tar
   kubectl scale statefulset codeq --replicas=0
   ```

2. Write the volume of the first node, with steps 2 and 3 of
   [Recovery in Kubernetes](../../docs/recovery.md#in-kubernetes). Its claim is
   called `pebble-codeq-cluster-0`, and has the label of the new release.

3. Install the cluster, without `--wait`. Its values begin with `values-raft.yaml`,
   and `config.persistenceConfig.numShards` stays what it was. The first node forms the
   cluster alone, with what its volume holds, and the others wait to be added:

   ```bash
   helm install codeq-cluster oci://ghcr.io/osvaldoandrade/charts/codeq --version x.y.z -f my-cluster.yaml
   kubectl wait pod/codeq-cluster-0 --for=create --timeout=1m
   kubectl wait pod/codeq-cluster-0 --for=condition=Ready --timeout=10m
   ```

4. The first node serves already. Look at the members of the cluster:

   ```bash
   kubectl port-forward service/codeq-cluster 8081:80 &
   export CODEQ_BASE_URL=http://localhost:8081 CODEQ_PRODUCER_TOKEN=...
   codeq cluster members
   ```

   There has to be one, `codeq-cluster-0`. Three mean that the release did not find the
   volume and formed a cluster without your tasks: nothing is lost, so uninstall it,
   delete its claims, and begin again with step 2 and the right name for the claim.

   Then add the others:

   ```bash
   codeq cluster add codeq-cluster-1 --raft-addr codeq-cluster-1.codeq-cluster-headless.codeq.svc:7000 --http-addr http://codeq-cluster-1.codeq-cluster-headless.codeq.svc:8080
   codeq cluster add codeq-cluster-2 --raft-addr codeq-cluster-2.codeq-cluster-headless.codeq.svc:7000 --http-addr http://codeq-cluster-2.codeq-cluster-headless.codeq.svc:8080
   kubectl rollout status statefulset/codeq-cluster --timeout=5m
   ```

5. Point your clients at the Service `codeq-cluster`. Uninstall the old release when you
   are sure. Its volume stays until you delete the claim.

A cluster becomes a single node the same way, without step 4. The claim has a name of
your choice then, and the new release gets it with
`persistence.pebble.existingClaim`.

## Volumes

A single node has the claim `codeq-pebble` with the tasks. Each node of a cluster has
its own: `pebble-codeq-0`, `pebble-codeq-1` and so on.

**In a cluster a task is on the disks of most nodes before its producer has the
answer.** So a crash of all nodes loses none, and the disks decide how long a write
takes: choose a storage class with fast ones
([figures](../../docs/performance.md#a-cluster-with-and-without-the-syncs)). A single
node answers first, and a crash can take the tasks of the last 100 ms, or of a longer
time on a slow disk. `config.persistenceConfig.fsyncOnCommit` changes either
([what a crash can take](../../docs/storage-safety.md#when-an-acknowledged-write-is-on-the-disk)).

**Uninstalling keeps the claims.** An install with the same name, in the same
namespace, goes on with the tasks. To get rid of them, delete the claims:

```bash
kubectl delete pvc --selector app.kubernetes.io/instance=codeq
```

**A volume you already have**, such as one made from a snapshot, goes into
`persistence.pebble.existingClaim`. That is for a single node.

### A lost volume

A node of a cluster gets everything again from the others. It has also forgotten
which tasks it confirmed, so it does not count as a member any more: it does not
serve until you remove it from [the cluster](#members-of-the-cluster) and add it
again ([why](../../docs/storage-safety.md#a-node-that-starts-with-an-empty-data-directory)).
Do this for one node at a time, while the others are ready. For `codeq-2` of
a release called `codeq` in the namespace `codeq`:

```bash
codeq cluster remove codeq-2
kubectl delete pvc pebble-codeq-2 --wait=false
kubectl delete pod codeq-2
codeq cluster add codeq-2 --raft-addr codeq-2.codeq-headless.codeq.svc:7000 --http-addr http://codeq-2.codeq-headless.codeq.svc:8080
```

Leave out the two in the middle when the pod runs with a volume that is empty.

### More disk

The storage class has to allow it (`allowVolumeExpansion`). For a single node,
raise `persistence.pebble.size` and upgrade.

Kubernetes does not change the claims of a cluster that way, and refuses the
upgrade. Enlarge the claims, delete the StatefulSet but not its pods, and upgrade
with the new size, which makes the StatefulSet again. The pods go on running:

```bash
for node in 0 1 2; do
  kubectl patch pvc pebble-codeq-$node -p '{"spec":{"resources":{"requests":{"storage":"50Gi"}}}}'
done
kubectl delete statefulset codeq --cascade=orphan
helm upgrade codeq oci://ghcr.io/osvaldoandrade/charts/codeq --version x.y.z -f my-values.yaml
```

### Volumes for artifacts

Up to v0.9.0 the server could store files that workers sent with a result. With
`persistence.artifacts.enabled` the chart made a volume for them: the claim
`codeq-artifacts` of a single node, or `artifacts-codeq-0` and so on in a cluster. The
server uses neither since v1.0.0. No upgrade deletes them, so delete the claims when you
need none of the files any more.

In a cluster, first leave `persistence.artifacts.enabled` and `persistence.artifacts.size`
as they are: Kubernetes lets no upgrade take a volume away from the nodes. To be rid of it,
delete the two values, the StatefulSet but not its pods, and upgrade again. When every
node has been replaced, the claims go too:

```bash
kubectl delete statefulset codeq --cascade=orphan
helm upgrade codeq oci://ghcr.io/osvaldoandrade/charts/codeq --version x.y.z -f my-values.yaml
kubectl rollout status statefulset/codeq
kubectl delete pvc artifacts-codeq-0 artifacts-codeq-1 artifacts-codeq-2
```

## Metrics and network policy

Every pod serves `/metrics` on its HTTP port, without a token. With the Prometheus
operator, `serviceMonitor.enabled` scrapes each of them.

`networkPolicy.enabled` closes the port that the nodes use among themselves to
everyone else, and lets only `networkPolicy.clients` in on the others: your
producers and workers, the ingress controller, Prometheus. While the list is empty
everyone may use those.

[`values.yaml`](values.yaml) has all the values and explains them.
