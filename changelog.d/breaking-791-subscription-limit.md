- `limits.maxSubscriptionsPerTopic` (`LIMITS_MAX_SUBSCRIPTIONS_PER_TOPIC`) bounds how
  many subscriptions a topic can have, as v0.8.0 announced. A server does not start
  with a value over 100, and `0` means 16 and no longer no limit. If you have set it,
  lower it to 100 or less before you upgrade, or delete it
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
