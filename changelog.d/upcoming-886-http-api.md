- From v0.9.0 the worker routes answer `403` with `forbidden` to a valid token that
  has no `eventTypes` or no scope at all. v0.8.0 answers `401` with `unauthorized`,
  as it does to a token that is not valid. The `message` still says what the token
  lacks. If your worker gets a new token after a `401`, see to it that it reports a
  `403` as an error: a new token of the same kind does not help
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
