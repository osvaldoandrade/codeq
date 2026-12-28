- Workers that share a token can tell themselves apart over HTTP: the header
  `X-Worker-Id` names the worker on every request that claims a task or is about a
  claimed one. A process that has lost its lease to another one then gets
  `not_lease_owner`, as on the worker stream. Without the header the worker is the
  subject of the token, as before. While a node of the cluster still runs v0.7.0, the
  header has no effect and a lease belongs to the subject of the token. A worker that
  sends a name already then loses the leases it holds when the last node is upgraded,
  so send the header after the upgrade
  ([#906](https://github.com/osvaldoandrade/codeq/issues/906)).
