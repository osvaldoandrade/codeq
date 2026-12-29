- The gauge `codeq_retention_behind_seconds` says for each shard how long ago the oldest
  finished task should have been removed. The alert
  [`CodeqRetentionBehind`](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#codeqretentionbehind)
  tells when a shard has not kept up for an hour
  ([#946](https://github.com/osvaldoandrade/codeq/issues/946)).
