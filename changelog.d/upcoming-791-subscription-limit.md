- From v0.9.0 a topic can have subscriptions
  ([ADR 0025](https://github.com/osvaldoandrade/codeq/blob/main/docs/adr/0025-fan-out-topics.md)),
  and `limits.maxSubscriptionsPerTopic` (`LIMITS_MAX_SUBSCRIPTIONS_PER_TOPIC`) bounds
  how many. Today the setting does nothing. v0.9.0 does not start with a value over
  100, and `0` means 16 there and no longer no limit. If you have set it, lower it to
  100 or less before you upgrade, or delete it
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
