- From v0.6.0 the server enforces limits it does not have today and refuses
  a request over one. The body of a create or of a result is limited to
  1 MiB, `delaySeconds` and `runAt` to 30 days ahead, and `leaseSeconds` of
  a claim or of a heartbeat to 12 hours. The batch limits of the HTTP API
  (100 creates, 100 results, 10 claims) also apply on the gRPC streams.
  Each limit is a configuration key with that default. Check your largest
  payloads, longest delays and longest leases now, and raise the limit when
  you upgrade if you need more
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
- From v0.6.0 a command name follows the rule task IDs already follow: 1 to
  200 characters of `[A-Za-z0-9._:@+-]`, starting with a letter or a digit.
  Creating a task, a schedule or a topic under any other name is refused.
  Tasks already stored under such a name stay readable and claimable, so
  move producers to a conforming name before you upgrade and let workers
  drain the old one
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
- This release warns about the requests that these limits and this rule will
  refuse. It counts each one in the metric
  `codeq_upcoming_refusal_total{kind}` and logs its route, tenant and value
  with the message `v0.6.0 will refuse this request`. Check the counter of
  every node before you upgrade
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
