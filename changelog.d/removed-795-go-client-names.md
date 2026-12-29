- The names of the Go clients that v0.9.0 deprecated are gone, so a program that uses one
  does not compile with this release. Build it with v0.9.0 before: tools such as
  `staticcheck` name each place there. What to write instead
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)):
  - For `Connect` and `Session` of `pkg/producerclient`, call `Produce` and `ProduceBatch`
    on the `Client`, which connects by itself. Its `ProduceBatch` returns an error when one
    of the creates has failed, where that of a session had it in the results alone.
  - For `Abandon()` of `pkg/workerclient`, return `Defer(0, "")`.
  - Delete what compares an error with `ErrDraining` of one of the clients: `Run` and the
    `Client` go on at another node by themselves.
  - Delete `Config.IdleBackoff` and what reads `Task.LeaseUntil` of `pkg/workerclient`: the
    client chooses its pauses and renews the leases itself.
