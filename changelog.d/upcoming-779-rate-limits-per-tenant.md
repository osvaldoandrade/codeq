- From v0.7.0 the rate limits of the API (`rateLimit.producer`,
  `rateLimit.worker`, `rateLimit.admin`) are counted for each tenant, where they
  are counted for each token today, and they also apply to creates and claims on
  the gRPC streams. If you set them, check that the values fit a whole tenant
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
