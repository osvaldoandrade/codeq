- The fault-injection scenarios now fill the data volume of a node, kill a node
  while it starts, as its store opens and while a snapshot of the leader comes
  in, change the members of a cluster that is cut in two, run the faults against
  several shards and set the clock of the machine. A soak of two hours, the
  scenarios with five minutes of faults each and every fuzz target run every
  night.
  [Resilience](https://github.com/osvaldoandrade/codeq/blob/main/docs/resilience.md)
  says what each scenario shows, has the report of a run, and names what is not
  covered: a slow disk, clocks that differ between the nodes, and one cluster that
  runs for days
  ([#802](https://github.com/osvaldoandrade/codeq/issues/802)).
- `make fuzz` fuzzes every fuzz target of the module, where it ran three of nine,
  and `make test-chaos-soak` runs the soak
  ([#802](https://github.com/osvaldoandrade/codeq/issues/802)).
