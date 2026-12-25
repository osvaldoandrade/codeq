- The server no longer prints its list of routes at every start. The lines
  started with `[GIN-debug]`, were no JSON and ignored `logLevel`. Set
  `GIN_MODE=debug` to see them; setting `GIN_MODE=release` is not needed any
  more ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
