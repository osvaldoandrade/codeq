- `allowProducerAsWorker` (`ALLOW_PRODUCER_AS_WORKER`) is deprecated, and v0.7.0
  removes it. It lets every producer token of the installation consume. Give the
  tokens that consume the worker scopes they use and `eventTypes`, then turn it
  off; `docs/security/scopes.md` has the steps. Until then it works as before,
  and the server logs one warning at startup, with the event
  `codeq_deprecated_setting`. `codeq install` no longer turns it on for the size
  `dev`, whose token is a worker's without it
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
