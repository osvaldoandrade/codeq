- codeQ keeps an audit trail of administrative actions: who changed a topic, who
  changed or ran a schedule, who paused, resumed or purged a queue, who requeued,
  cancelled, deleted or cleaned up tasks, when, and what came of it. An action that
  a rule of codeQ refuses is recorded too, and one that changes nothing is not. The
  records are replicated and hold no payload, token or webhook. `docs/audit.md`
  describes them ([#790](https://github.com/osvaldoandrade/codeq/issues/790)).
- `GET /v1/codeq/admin/audit` lists the records of the token's tenant, the newest
  first, with the filters `since`, `until`, `action`, `actor` and `target`. It needs
  the scope `codeq:queues:read` or `codeq:admin`; a token with `codeq:operator`
  reads every tenant with `allTenants=true`
  ([#790](https://github.com/osvaldoandrade/codeq/issues/790)).
- A Raft cluster writes audit records from cluster version 3 on, which it reaches
  by itself once every node runs v0.8.0 or later. Below it the actions are only
  logged and the listing is empty
  ([#790](https://github.com/osvaldoandrade/codeq/issues/790)).
- The setting `audit.retentionSeconds` (`AUDIT_RETENTION_SECONDS`) says how long a
  record is kept. The default is 90 days. v0.7.x refuses a configuration file with
  a key it does not know: add the key once every node runs v0.8.0 or later, and
  remove it before a node goes back. The environment variable does no harm there
  ([#790](https://github.com/osvaldoandrade/codeq/issues/790)).
- Every record is also one line of the log, with `"event":"codeq_audit"`. The
  metric `codeq_audit_write_failures_total` counts the actions whose record could
  not be stored: set an alert on it
  ([#790](https://github.com/osvaldoandrade/codeq/issues/790)).
