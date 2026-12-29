- The server removes finished tasks for as long as there are any whose retention is over.
  It used to do so for 10 seconds in every 30, and a shard that finished more than about
  2,000 tasks a second for days kept more and more of them. Claims and results no longer
  wait while it reads those tasks from the disk. How many go in a second
  [depends on the disk](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#what-the-server-removes-by-itself)
  ([#946](https://github.com/osvaldoandrade/codeq/issues/946)).
