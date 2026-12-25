- `webhooks.denyPrivateNetworks` defaults to `true`, as v0.5.16 announced. The
  server no longer calls a task or schedule `webhook` or a subscription
  `callbackUrl` whose host is, or resolves to, a loopback, private (RFC 1918),
  link-local, unique-local, carrier-grade NAT or unspecified address, and it
  answers `400` when a client registers such an address. If your receivers are
  inside your network, list them in `webhooks.allowedHosts`
  (`WEBHOOKS_ALLOWED_HOSTS`: exact hosts, IP addresses or `*.suffix`, for
  example `*.svc.cluster.local`), or set `webhooks.denyPrivateNetworks: false`
  (`WEBHOOKS_DENY_PRIVATE_NETWORKS=false`). Once the list is not empty, only
  listed hosts are accepted. A value you have already set is kept. Webhooks and
  subscriptions registered before the upgrade stay; a call to a private address
  is refused, logged and counted in
  `codeq_webhook_deliveries_total{outcome="failure"}`
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
