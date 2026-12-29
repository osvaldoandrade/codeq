- To find a key, the store reads fewer blocks from its files. The bloom filters that
  tell it which tables do not have the key were never written. Now they are. A claim of
  a task that has waited for long reads 1.5 blocks instead of 3.7. In our measurement
  with five million tasks a node did 9 % more creates, claims and completions, with 7 %
  less CPU for each. There is nothing to do: an existing store gets the filters with its
  compactions, and an earlier release still opens it
  ([#957](https://github.com/osvaldoandrade/codeq/issues/957)).
