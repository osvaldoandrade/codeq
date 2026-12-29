- `Close` of a `Session` of `pkg/producerclient` ended the whole program with the panic
  "send on closed channel" when a `Produce` was under way. The `Produce` returns an error
  now ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
