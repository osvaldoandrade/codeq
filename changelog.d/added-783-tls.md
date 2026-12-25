- The HTTP API, both streams and Raft can speak TLS. `tls.http`,
  `tls.workerStream`, `tls.producerStream` and `tls.raft` take a `certFile` and a
  `keyFile`, and `tls.default` is for every listener without a block of its own. A
  listener can also ask its clients for a certificate (`clientAuth`). Without the
  settings everything speaks plaintext, as before.
  [Transport security](https://github.com/osvaldoandrade/codeq/blob/main/docs/security/transport.md)
  is the guide ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- Between the nodes of a Raft cluster TLS is mutual: with `tls.raft.mode: strict` a
  node lets no peer in that has no certificate of the CA of the cluster. A cluster
  that runs moves to it in three rolling restarts, without downtime
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- Add the new settings to a node only once it runs v0.8.0, and take them out before
  it goes back to v0.7.0. An older server refuses to start with them in its file. It
  ignores the variables, and then speaks plaintext
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- The server takes a certificate that changes on disk without a restart, and logs
  one that is about to expire. `codeq_tls_certificate_expiry_timestamp_seconds`
  says when each certificate in use expires
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- `raft.peerHTTPCAFile` names the CA for the `https://` addresses in
  `raft.peerHTTPAddrs`. A node presents the certificate of its own HTTP listener to
  a peer that asks for one
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- The Go clients take a `tls.Config` in `TLS`, and `Insecure` for a connection that
  is meant to be plaintext. A client with neither still connects in plaintext and
  now logs a warning ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- The CLI has the flags `--ca-cert`, `--client-cert`, `--client-key` and
  `--insecure`, and `codeq init` stores them in the profile
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- The Helm chart mounts a Secret with a certificate for each listener
  (`tls.<listener>.secretName`), and its probes, the nodes and the `ServiceMonitor`
  use HTTPS when the API has one. It can ask cert-manager for the Secrets
  (`tls.certManager`). [Its README](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#tls)
  has the steps for a cluster that runs
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
