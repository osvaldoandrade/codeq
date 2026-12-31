- When a server refuses the connection of the command line, as it does with a client
  certificate that it does not take, the reason that `codeq` prints is what the server
  said, such as `remote error: tls: certificate required`. Now and then it had
  `readLoopPeekFailLocked:` in front of that, a word of the HTTP library for when it
  came to know
  ([#1018](https://github.com/osvaldoandrade/codeq/issues/1018)).
