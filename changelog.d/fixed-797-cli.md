- After `codeq install --execute` in the size `dev` the other commands work: the profile
  has the address and the token of the server that was started. A profile of another
  server stays as it is
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `--iam-base-url`, `--iam-api-key` and their variables win over the profile, as every
  other setting does ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq auth login` works with a password that has a quote or a backslash in it, and
  reads the email address and the password from a pipe
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq init` shows only a part of the stored API key when it asks for one
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
