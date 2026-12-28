- `POST /v1/codeq/tasks/claim/batch` takes all its tasks at once. Until now it claimed
  one after the other, and each waited for a sync of its own when the server syncs
  every write, as a cluster now does by default. Where a claim took 70 ms, a batch of
  ten took 780 ms and takes 90 ms now
  ([#787](https://github.com/osvaldoandrade/codeq/issues/787)).
