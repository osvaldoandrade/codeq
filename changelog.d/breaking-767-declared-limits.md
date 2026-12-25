- The server refuses a request over one of its limits, and never cuts it down
  to the limit. The defaults are a body of 1 MiB for a create, a batch create,
  a result and a batch of results (`413 payload_too_large`), 30 days for
  `delaySeconds` and `runAt`, and 12 hours for `leaseSeconds` of a claim and
  `extendSeconds` of a heartbeat (`400 invalid_request`). Each limit is a
  setting: `limits.maxBodyBytes`, `limits.maxDelaySeconds` and
  `limits.maxLeaseSeconds`, or `LIMITS_MAX_BODY_BYTES`,
  `LIMITS_MAX_DELAY_SECONDS` and `LIMITS_MAX_LEASE_SECONDS` in the
  environment. If your clients need more, set the limit on every node before
  you upgrade; earlier releases ignore the settings. On v0.5.16 the metric
  `codeq_upcoming_refusal_total` counts the requests that need it. In Raft
  mode a body may be at most 16 MiB. A delay or a lease of more than 292
  years, which used to overflow and end at once, is refused with the others.
  `docs/limits.md` has the details
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
- The batch limits, 100 creates, 100 results and 10 claims, hold on the gRPC
  streams too, and are settings: `limits.maxCreateBatch`,
  `limits.maxResultBatch` and `limits.maxClaimBatch`. A worker that asks for
  more than 10 tasks in one `Ready`, such as one built with a `BatchSize` over
  10, gets a `ServerError` and no tasks: raise `limits.maxClaimBatch` or lower
  the size before you upgrade
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
- A task, a schedule or a topic is created only under a name of 1 to 200
  characters from `[A-Za-z0-9._:@+-]` that starts with a letter or a digit.
  What is stored under another name keeps working: a task can be read, claimed
  and completed, and a schedule keeps firing. The server logs a warning with
  the event `codeq_schedule_old_command` when such a schedule fires, at most
  once an hour for each; store it again under another command. This release
  also finds the waiting tasks of a command that contains `/` after a restart;
  the releases from v0.4.0 to v0.5.17 do not
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
- A server whose `defaultLeaseSeconds` is larger than `limits.maxLeaseSeconds`,
  or that has a limit out of range, does not start and names the setting
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
