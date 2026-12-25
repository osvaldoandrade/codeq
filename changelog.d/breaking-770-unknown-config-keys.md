- The server refuses to start with a configuration it does not fully
  understand. It used to ignore what it did not understand and run with the
  default. Run `codeq-server --validate` of this release with your
  configuration file and the environment of your server before you upgrade; it
  lists everything below that applies to you
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)):
  - A key of the configuration file that is not a setting, at the top level,
    below another key or in `persistenceConfig` (`PERSISTENCE_CONFIG`
    included). Correct the key or delete it. A file that is more than one YAML
    document is refused too.
  - `CODEQ_CONFIG_PATH` naming a file that does not exist. Unset the variable
    to run without a file.
  - An environment variable that should be a number or a boolean and is not.
    A boolean is `true`, `1`, `yes`, `false`, `0` or `no`; `RAFT_ENABLED=on`,
    for example, used to mean `false`.
  - An entry of `RAFT_PEERS`, `RAFT_PEER_HTTP_ADDRS` or `RAFT_PEER_DIAL_ADDRS`
    that is not `id=address`. It used to be dropped.
  - An `env` other than `dev` and `prod`. Any other value was treated as
    `prod`, so write `prod`.
  - A `logLevel` other than `debug`, `info`, `warn` and `error`, or a
    `logFormat` other than `json` and `text`.
  - A `timezone` that is not an IANA time zone, which used to mean UTC, and a
    `backoffPolicy` other than `exp_full_jitter`, `exp_equal_jitter`,
    `exponential`, `linear` and `fixed`, which used to mean `exp_full_jitter`.
    To keep what your server does today, write that value.
  - Without `raft.muxEnabled`, a peer whose port plus the index of a shard is
    over 65535. That shard could never reach it.
  - A command line argument other than `--validate`.
- For programs that import `pkg/config`: `LoadConfig` and `LoadConfigOptional`
  return the errors above, `LoadConfigOptional` no longer ignores a file that
  does not exist, and neither function logs. `Config.Validate` joins its errors
  one per line and drops the prefix `config validation failed`
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
