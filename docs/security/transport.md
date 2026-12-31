# Transport security

The server listens on up to four ports: the HTTP API, the worker stream, the
producer stream and Raft. The first three speak TLS once they have a certificate,
and [Raft](#raft) once it also has a mode. Until then they speak plaintext. An
installation whose TLS ends in a proxy or in a service mesh does not have to change
anything. The design is [ADR 0022](../adr/0022-transport-security.md).

The settings need v0.8.0. Add them to a node once it runs that release, and take
them out before it goes back to v0.7.0. An older server refuses to start with a
key it does not know, but **it ignores the variables and speaks plaintext**.

## Give the listeners a certificate

| Block | Listener | Its variables start with |
|---|---|---|
| `tls.http` | The API, the probes and `/metrics`, at `port` on `bindAddr` | `TLS_HTTP_` |
| `tls.workerStream` | The worker stream, at `workerStreamAddr` | `TLS_WORKER_STREAM_` |
| `tls.producerStream` | The producer stream, at `producerStreamAddr` | `TLS_PRODUCER_STREAM_` |
| `tls.raft` | Raft, at `raft.bindAddr`, and the connections to the peers | `TLS_RAFT_` |
| `tls.default` | Every listener above whose block is empty | `TLS_DEFAULT_` |

Every block has these settings:

| Setting | Its variable ends in | Default | Meaning |
|---|---|---|---|
| `certFile` | `CERT_FILE` | none | The certificate in PEM, followed by the intermediate ones if there are any |
| `keyFile` | `KEY_FILE` | none | The private key of the certificate, in PEM |
| `clientCAFile` | `CLIENT_CA_FILE` | none | The CAs that the certificates of clients have to chain to, in PEM |
| `clientAuth` | `CLIENT_AUTH` | `none` | What the listener [asks of its clients](#certificates-of-clients): `none`, `request` or `require` |
| `minVersion` | `MIN_VERSION` | `1.2` | The lowest version of TLS it accepts: `1.2` or `1.3` |

```yaml
tls:
  default:
    certFile: /etc/codeq/tls/tls.crt
    keyFile: /etc/codeq/tls/tls.key
  http:                                 # another certificate for the API
    certFile: /etc/codeq/api/tls.crt
    keyFile: /etc/codeq/api/tls.key
    minVersion: "1.3"
```

- A block that has a setting replaces `tls.default` as a whole. Nothing is taken
  from both, so it needs a `certFile` and a `keyFile` of its own.
- A listener with a certificate takes no plaintext any more. Its clients have to
  change to `https://`, and so have the probes and whatever scrapes `/metrics`.
  Only Raft can take both [for a while](#move-a-running-cluster-to-tls).
- A node of a cluster sends the clients of its [streams](../streams.md#in-a-cluster) to
  the leader, by the host of its
  [HTTP address](../cluster-operations.md#the-addresses-of-the-nodes). The certificates
  of the streams have to be good for these hosts, or for the ones that
  [two settings](../../deploy/config/README.md#streams) name in their place.
- Files that cannot be used stop the start: a missing one, one that is not PEM, a
  key that belongs to another certificate. The error names the setting and the
  file. An expired certificate does not stop it, because the server takes a new
  one [as soon as it is there](#new-certificates-without-a-restart).
- `codeq-server --validate` reads the files too. One that is missing, that it may
  not read, or that has expired gives a line with `[WARN]` and does not change
  the exit status, because a configuration is often checked on another machine.

On Kubernetes the [Helm chart](../../helm/codeq/README.md#tls) mounts the Secrets,
writes these settings, and can ask cert-manager for the certificates.

## Certificates of clients

| `clientAuth` | A client that presents no certificate | A client that presents one |
|---|---|---|
| `none` | is let in | is let in, and the listener does not look at it |
| `request` | is let in | is let in if it is valid and chains to `clientCAFile` |
| `require` | is refused | is let in if it is valid and chains to `clientCAFile` |

A certificate opens the connection and does nothing else. Every request needs
its token as before, and who the client is comes from the token.

Why a client was refused is on the standard error of the server for the HTTP
listener, in a line with `TLS handshake error`. For the streams it is there when the
server runs with `GRPC_GO_LOG_SEVERITY_LEVEL=info`.

### Probes and a certificate for every client

The kubelet has no certificate to present, and `/livez` and `/readyz` are served
by the HTTP listener. With `clientAuth: require` no probe gets through, and
Kubernetes restarts the pod for ever.

**Use `clientAuth: request` for the HTTP listener**, and an `httpGet` probe with
`scheme: HTTPS`; the kubelet does not verify the certificate of the server.
What `request` gives up is small: a client without a certificate reaches the
probes, `/version` and `/metrics`, which need no token, and every other route
still asks for one. The streams can use `require`: no pod needs a probe on their
ports. A load balancer that asks for [their health](../../README.md#architecture)
then has to present a certificate.

If the HTTP listener has to refuse such clients too, there are two ways:

- Let a proxy in front of the server ask for the certificates, and keep `request`
  on the server.
- Use `require` with a `tcpSocket` probe. It only says that the port is open, so a
  node that has lost its leader goes on getting traffic. Each probe also leaves a
  line about a failed handshake in the log. The Helm chart refuses `require` for
  the HTTP listener, because its probes use `httpGet`.

## Raft

`tls.raft` is always mutual: the two ends of a connection both present a
certificate, and each checks that the other one chains to its `clientCAFile`.
That is all it takes to be a peer. Names are not compared.

- **Sign the certificates of the nodes with a CA that signs nothing else.** Whoever
  has a certificate of that CA can be a peer, and a peer reads and writes
  everything. A public CA, or the one of a whole company, lets in far more than the
  cluster. So does the CA that signs certificates for the clients of the API: do not
  let Raft use `tls.default` when the `clientCAFile` there is that one.
- A certificate of a node has to be good for a server and for a client. If it
  lists extended key usages, it needs both `serverAuth` and `clientAuth`. The
  server refuses to start with one that lacks either, and refuses a peer with one.
  That keeps out who has a certificate for clients only, but not who has one that
  lists no usage at all.
- The nodes may share a certificate or have one each.
- The server reads no revocation lists. To shut out a certificate before it
  expires, [change the CA](#change-the-ca).

| Setting | Variable | Default | Meaning |
|---|---|---|---|
| `tls.raft.mode` | `TLS_RAFT_MODE` | `off` | See the next table |
| `tls.raft.dialTLS` | `TLS_RAFT_DIAL_TLS` | `false` | Only for the mode `permissive`: open the connections to the peers with TLS |
| `raft.peerHTTPCAFile` | `RAFT_PEER_HTTP_CA_FILE` | the CAs of the system | The CAs for the `https://` addresses in `raft.peerHTTPAddrs` |
| `raft.allowInsecure` | `RAFT_ALLOW_INSECURE` | `false` | Plaintext Raft off loopback [is meant](#what-stays-plaintext). Without it the server does not start with the mode `off` on such an address |

| Mode | Takes | Opens |
|---|---|---|
| `off` | plaintext | plaintext |
| `permissive` | TLS and plaintext | TLS with `dialTLS: true`, plaintext without |
| `strict` | TLS | TLS |

`permissive` and `strict` need a certificate and a `clientCAFile`, in `tls.raft` or
in `tls.default`. A certificate in `tls.default` alone does not turn TLS on for
Raft. With `off` the server starts only when `raft.bindAddr` is on loopback or
[`raft.allowInsecure`](#what-stays-plaintext) is `true`. A new cluster starts with:

```yaml
tls:
  raft:
    certFile: /etc/codeq/raft/tls.crt
    keyFile: /etc/codeq/raft/tls.key
    clientCAFile: /etc/codeq/raft/ca.crt
    mode: strict
```

### Move a running cluster to TLS

A node that speaks only plaintext and one that speaks only TLS do not understand
each other. A running cluster therefore changes in three rolling restarts, and
does not lose its quorum in any of them. In each, restart one node at a time and
wait until `GET /readyz` answers `200` before you go on.

| Restart | `tls.raft` of every node | What a node does afterwards |
|---|---|---|
| 1 | the certificate, and `mode: permissive` | takes TLS and still opens plaintext |
| 2 | also `dialTLS: true` | opens TLS |
| 3 | `mode: strict`, and no `dialTLS` | refuses whatever is not TLS |

**Finish one restart on every node before you begin the next.** A node that opens
TLS to one that has not had its first restart gets no answer. With the Helm chart
each restart is [one upgrade](../../helm/codeq/README.md#tls-in-a-cluster-that-runs),
and the chart refuses to leave one out.

Before the third, look at
`codeq_raft_connections_total{direction="dialed",outcome="plaintext"}` on every
node. It counts from the start of the node, so it is not there after the second
restart. A node that has it still opens plaintext.

The port is closed only by `strict`. Until then a peer without a certificate gets
in as before, and every start logs a warning that says so. A cluster that had
`raft.allowInsecure: true` can take it out with the third restart.

The way back is the same way: `permissive` with `dialTLS: true`, then without it,
then `off`, which needs `raft.allowInsecure: true` again on an address off loopback.

### The HTTP listeners of the nodes

The nodes also call each other over HTTP: a follower sends a write on to the
leader, and the leader asks every node which release it runs. When `tls.http` has
a certificate:

- Every node needs `https://` in `raft.peerHTTPAddrs`, and the certificate of a
  node has to be good for the host name that its peers use there. A node whose own
  entry is still `http://` refuses to start.
- A node that the others know only from `codeq cluster add` needs the command once
  more after its restart, with the `https://` address
  ([the addresses of the nodes](../cluster-operations.md#the-addresses-of-the-nodes)).
- `raft.peerHTTPCAFile` names the CA of these certificates. Without it the CAs of
  the system count.
- A node that a peer asks for a certificate presents the one of its own
  `tls.http`. With `require` this one has to be good for a client and chain to the
  `clientCAFile`; a server whose certificate does not hold refuses to start. The
  ones of public CAs often are for servers only. With `request` that is no
  problem: the node then presents none.

The HTTP listener has no mode that takes both, so it changes in one rolling
restart. Until the last node has had it, a node cannot send a write on to a leader
on the other side of the change. It answers `503 leader_unavailable`: nothing was
written, and the client should send the request again. A large request may end in
`502 leader_forward_interrupted` instead
([errors](../errors.md#which-requests-to-send-again)). Restart the leader last. The
clients change to `https://` with the nodes, so choose a quiet time, or put a proxy
in front that hides the change from them.

## New certificates without a restart

The server looks at the files every five seconds. Once they have changed, every new
connection uses what they hold: on all listeners, between the nodes, and in the
calls to the HTTP listeners of the peers. Open connections stay as they are. What
the configuration itself says, such as a path, `clientAuth` or `mode`, takes a
restart.

- Files that do not fit together change nothing: one that is missing or half
  written, or a key that belongs to another certificate. The server goes on with
  what it has, says so in the log, and takes the new files once they fit. It
  does not matter in which order a tool writes them.
- Mount a directory into a container, not single files. A file that is mounted by
  itself, with `subPath` on Kubernetes or as a file with Docker, stays the old one
  when a tool puts a new file in its place.

### When a certificate has expired

New connections fail, and open ones go on. Clients refuse the server. A node whose
Raft certificate has expired can neither call its peers nor be called, so it falls
behind when a connection breaks, and the cluster loses its quorum if that happens
to a majority. A restart does not help and is not needed: put a valid certificate
into the files, and the node takes it within seconds.

The server says so before it comes to that. These are its log events, in the
attribute `event`:

| Event | Level | When |
|---|---|---|
| `codeq_certificate_loaded` | info | At the start, for each block. Has the `subject`, the `serial` and `notAfter` |
| `codeq_certificate_reloaded` | info | A new certificate is in use |
| `codeq_certificate_reload_failed` | error | The files have changed and cannot be used. `err` says why |
| `codeq_certificate_expires_soon` | warn | A tenth of its time is left, or 14 days if that is less. Again every six hours |
| `codeq_certificate_expired` | error | A certificate in use has expired. Again every six hours |
| `codeq_raft_connection_refused` | warn | Something connected to the Raft port without TLS or without a valid certificate. At most once a minute for each host |
| `codeq_raft_data_format_refused` | error, and warn on the node that was dialed | A connection between two nodes for Raft was ended, with or without TLS, because the other end names another [data format](../upgrading.md#the-data-format) or none. `dataFormatVersion` is the one of this node and `theirs` the one of the other. Once for each peer, and not with every request that fails for it |
| `codeq_raft_tls_permissive` | warn | At the start, while `tls.raft.mode` is `permissive` |

And these its metrics. `setting` is the one that names the file, such as
`tls.http.certFile`. A listener that uses `tls.default` is reported under its own
name.

| Metric | Labels | What it says |
|---|---|---|
| `codeq_tls_certificate_expiry_timestamp_seconds` | `setting` | When the certificates in use expire, as a Unix time. The first one of a file with several |
| `codeq_tls_reloads_total` | `setting`, `outcome` | `ok`: a new certificate was taken. `failed` grows for as long as the files cannot be used |
| `codeq_raft_connections_total` | `direction`, `outcome` | Raft connections, `accepted` and `dialed`, that use `tls` or `plaintext` or have `failed`. Counted while the mode is `permissive` or `strict` |

[`CodeqCertificateExpiring`](../observability.md#codeqcertificateexpiring) is the
alert for a renewal that does not happen:

```promql
codeq_tls_certificate_expiry_timestamp_seconds - time() < 7 * 24 * 3600
```

### Change the CA

Three steps, each of them a change of files and no restart. Finish one on every
node before the next:

1. `clientCAFile` and `raft.peerHTTPCAFile` hold both CAs, the old one and the new
   one.
2. Every node has a certificate of the new CA.
3. The files hold the new CA alone. Connections that were opened with a certificate
   of the old one stay open until they end or the node restarts.

## Clients

**Go.** The [clients](../../README.md#go-sdk) encrypt the connection to an `https` URL in
`HTTPBaseURL`, and trust the CAs of the system. For the address of a stream in `Addr`, and
for a CA of your own, their `Config` takes a `tls.Config` in `TLS`. An empty one trusts
the CAs of the system:

```go
pem, err := os.ReadFile("ca.crt")
if err != nil {
	return err
}
pool := x509.NewCertPool()
pool.AppendCertsFromPEM(pem)

client, err := producerclient.New(producerclient.Config{
	Addr:  "codeq.example.com:9092",
	Token: token,
	TLS:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
})
```

`Insecure: true` says that plaintext is meant. A client that has none of these still
connects in plaintext, and logs a warning.

**The CLI** takes the settings from its flags, then from the environment, then from
the profile. `codeq init` with the flags stores them in the profile.

| Flag | Variable | Meaning |
|---|---|---|
| `--ca-cert` | `CODEQ_CA_CERT` | A PEM file with the CAs to trust instead of the ones of the system |
| `--client-cert`, `--client-key` | `CODEQ_CLIENT_CERT`, `CODEQ_CLIENT_KEY` | The certificate for a server that asks for one |
| `--insecure` | `CODEQ_INSECURE` | Do not check the certificate of the server |

```bash
codeq init --base-url https://codeq.example.com:8080 --ca-cert ./ca.crt
```

`--insecure` still encrypts, but whoever answers gets the token. Use it on a machine
of your own and nowhere else. It is not the `Insecure` of the Go clients, which
means no TLS at all.

## What it costs

The benchmark `TestRaftBench_GRPCWithTLS` creates and completes tasks over the
streams of three clusters of three nodes. One speaks plaintext, one has TLS between
the nodes, and one has it on the streams as well. They take turns, 90 times for a
second each. The nodes ran with `fsyncOnCommit: false`. With the default they also
wait for their disks, and that was not measured.

| Compared with plaintext | Tasks per second | Processor time per task |
|---|---|---|
| TLS between the nodes | -4% (-11% to +7%) | +2% (-2% to +8%) |
| TLS between the nodes and on the streams | -8% (-21% to -3%) | +4% (+1% to +11%) |

These are medians, and with a confidence of 95% the real value is in the range next
to it. The ranges are wide because the machine, an Apple M1 Max with 10 cores, had
other work too. All nodes and clients ran on it, so the numbers have both ends of
every connection. A node with a machine of its own pays only for its end.

## What stays plaintext

- **Every listener without a certificate.** An upgrade to v0.8.0 changes nothing by
  itself.
- **Raft on loopback, and anywhere else only when you say so.** In plaintext nothing
  encrypts what Raft replicates, and nothing identifies a peer, so only the nodes may
  be able to reach the port. **The server refuses to start with Raft in plaintext on
  an address that other machines can reach**: a wildcard such as `:7000`, the address
  of an interface, or a name other than `localhost`. It names the address and stops
  before it opens anything:

  ```
  [ERROR] invalid configuration:
  [ERROR] raft.allowInsecure is not true, and Raft would listen without TLS at raft.bindAddr ":7000", which is off loopback: nothing encrypts what it replicates there, and nothing identifies a peer. Give the nodes certificates (tls.raft, see docs/security/transport.md), or set raft.allowInsecure: true where something else protects the port
  ```

  `codeq-server --validate` reports the same line without starting, so run it with the
  configuration of each node before an upgrade. There are two ways out:
  [give the nodes certificates](#raft), in a cluster that runs with the
  [three restarts](#move-a-running-cluster-to-tls). Or, if something else protects the
  port, such as a mesh or a network of its own, set `raft.allowInsecure: true`
  (`RAFT_ALLOW_INSECURE`), which says that plaintext is meant. An address on loopback
  needs neither, and the mode `permissive` starts without it. v0.8.0 started in
  every case and logged the warning `codeq_raft_plaintext`. The
  [Helm chart](../../helm/codeq/README.md#tls) refuses to install or upgrade a
  cluster that would not start.
- **The profiles** at `CODEQ_PPROF_ADDR`, which are off unless `CODEQ_PPROF=1` and
  listen on loopback unless told otherwise.

The calls of the server to others have settings of their own: the scheme of the URL
for webhooks (`webhooks.allowedSchemes`) and for key sets, and `tracingOtlpInsecure`
for the export of traces.
