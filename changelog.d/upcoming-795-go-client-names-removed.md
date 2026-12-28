- v1.0.0 removes the names of the Go clients that this release marks as deprecated:
  `Connect`, `Session` and `ErrDraining` of `pkg/producerclient`, and `Abandon`,
  `ErrDraining`, `Config.IdleBackoff` and `Task.LeaseUntil` of `pkg/workerclient`. **Replace
  `Connect` and `Session` before you upgrade your servers to v1.0.0:** a session opens the
  stream by its old name, which v1.0.0 does not serve. A server of this release logs the
  warning `codeq_deprecated_stream` for a tenant that still does so. The comment on each
  name says what takes its place
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
