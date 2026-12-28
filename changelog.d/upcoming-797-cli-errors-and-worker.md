- v0.9.0 changes what the CLI prints when a command fails. Today that is the answer of
  the server, twice: `error (404): {"error":"task_not_found","message":"no such task"}`.
  v0.9.0 prints one line with the code, the message, the HTTP status and the ID of the
  request, and then one that says what to do. The exit status stays `1`. If a script of
  yours takes the JSON out of the text, let it look for the code alone
  (`task_not_found`), which is in both
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- From v0.9.0 `codeq worker start` needs the scope `codeq:nack` to give a task back,
  where it needs `codeq:abandon` today. It gives tasks back with `--ack abandon`, which
  is the default. Add the scope to the token before you upgrade the CLI
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- From v0.9.0 `codeq worker start` ends with the exit status `1` when the server refuses
  its token. Today it writes a warning, asks again for ever and ends with `0` when you
  stop it. If something restarts the command when it fails, give that a pause and an
  alert ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
