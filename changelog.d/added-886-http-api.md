- The answer to a heartbeat over HTTP has the new end of the lease in
  `leaseUntil` ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- The history of a schedule says why a slot created no task. A slot whose task the
  server refuses has the new outcome `refused`, and `error` has the reason, also
  for a slot whose queue was full. The slot is given up, and the schedule goes on
  with the next one. Before, the server tried it again every second, and only the
  log said why. The outcome and the field need
  [cluster version](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md#the-cluster-version)
  3 ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
