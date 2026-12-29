- Some names of the Go clients are deprecated. Programs that use them still build, and Go
  tools report the use ([#795](https://github.com/osvaldoandrade/codeq/issues/795)):
  - `Connect` and `Session` of `pkg/producerclient`: call `Produce` and `ProduceBatch` on
    the `Client`. Its `ProduceBatch` returns an error when one of the creates has failed,
    where that of a session has it in the results alone.
  - `workerclient.Abandon()`: `Defer(0, "")` does the same.
  - `ErrDraining` of both clients: `Run` and the `Client` go on at another node by
    themselves and never return it.
  - `Config.IdleBackoff` and `Task.LeaseUntil` of `pkg/workerclient`: the client chooses
    its pauses and renews the lease itself. The first has no effect any more.
