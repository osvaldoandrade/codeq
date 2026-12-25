- From v0.6.0, `webhooks.denyPrivateNetworks` defaults to `true`. A task or
  schedule `webhook` and a subscription `callbackUrl` whose host is, or
  resolves to, a loopback, private (RFC 1918), link-local, unique-local,
  carrier-grade NAT or unspecified address is then refused with `400` when it
  is registered, and is not called. In v0.5.16 the setting exists and
  defaults to `false`. If your callbacks go to receivers inside your network,
  do one of these before you upgrade to v0.6.0: list the receivers in
  `webhooks.allowedHosts` (`WEBHOOKS_ALLOWED_HOSTS`; exact hosts, IP addresses
  or `*.suffix`, for example `*.svc.cluster.local`), or set
  `webhooks.denyPrivateNetworks: false`
  (`WEBHOOKS_DENY_PRIVATE_NETWORKS=false`). A host named in `allowedHosts` is
  allowed whatever address it has; once the list is not empty, only listed
  hosts are accepted. A value you set now is kept across the upgrade
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
