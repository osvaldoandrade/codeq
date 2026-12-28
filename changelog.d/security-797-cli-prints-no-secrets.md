- The help of the `codeq` command no longer shows secrets. It printed the values of
  `CODEQ_PRODUCER_TOKEN`, `CODEQ_WORKER_TOKEN` and `CODEQ_IAM_API_KEY` as the defaults
  of their flags. An error of `codeq auth login` no longer repeats the URL of the
  identity service, which has the API key in it. If the log of a CI job or an issue
  holds such an output of an earlier release, replace that token or key
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
