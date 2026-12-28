- The server no longer keeps every `idempotencyKey` for ever. It removes the keys of
  tasks that are gone, also those that earlier releases have left, so the data
  directory no longer grows with every create that was ever made. It does so
  [in the background and slowly](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#what-the-server-removes-by-itself):
  a million keys take about 17 minutes. What a key does has not changed: as long as the
  task is kept, a create with the key returns it, and after that it makes a new one
  ([how long a key counts](https://github.com/osvaldoandrade/codeq/blob/main/README.md#repeat-a-create-safely),
  [#928](https://github.com/osvaldoandrade/codeq/issues/928)).
- A slot of a schedule that is more than 48 hours old, and that the schedule has left
  behind, never fires again. The server used to keep a record of every slot for that
  ([#928](https://github.com/osvaldoandrade/codeq/issues/928)).
