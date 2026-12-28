- `codeq install --target kubernetes` installs the published chart of its own
  release; `--chart` takes another one. `small` is a single node, `medium` a Raft
  cluster of three and `large` one of five. Until now they asked for several
  servers on one volume, of which only one could run
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
