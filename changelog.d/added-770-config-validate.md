- `codeq-server --validate` checks the configuration, the file and the
  environment, without starting the server or opening a store or a port. It
  prints every error at once and exits with status 1, or prints the effective
  configuration as YAML, with its secrets masked, and exits with status 0
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
- The environment can now be set with `CODEQ_ENV`, as with `env` in the
  configuration file. The value is `dev` or `prod`, and the server logs it when
  it starts. The production compose file and the bundles that `codeq install`
  writes for the sizes `small`, `medium` and `large` set `prod`
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
- For programs that build their own server: `server.Main` is the main function
  of a server binary, with `--validate`, and `server.Validate` is the check
  alone. `config.Check` loads and validates in one pass. What is wrong with a
  configuration is reported as `config.UnknownKeyError`, `config.FileError`,
  `config.EnvError` and `config.ValueError`, joined in one error
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
