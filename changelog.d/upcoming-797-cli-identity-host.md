- From v0.9.0 the CLI has no identity service built in. Today `codeq init` and
  `codeq auth login` take `https://api.storifly.ai/v1/accounts` when you name no
  other address. v0.9.0 asks for the address, and ends with an error when there is
  nobody to ask. A profile that has one keeps it. If a script logs in on a new
  machine, let it pass `--iam-base-url` or set `CODEQ_IAM_BASE_URL`, which works with
  this release too ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
