- Commands stored before v0.6.0 may have a slash in their name, and the queue
  of one can look like a part of another: the entries of `jobs/acme/dlq/x` lie
  among the dead letters of the command `jobs` of the tenant `acme`. They were
  counted and listed with that queue, even if they were another tenant's, and
  a requeue of its dead letters or the repair of its expired leases could take
  them out of the index, after which no worker got the task once the server
  had started again. Every operation on a queue now leaves the entries of
  others alone
  ([#828](https://github.com/osvaldoandrade/codeq/issues/828)).
