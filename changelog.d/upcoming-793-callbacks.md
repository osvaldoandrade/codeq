- From v0.9.0 the callback to the `webhook` of a task or a schedule follows only the
  redirects `307` and `308`. After a `301`, `302` or `303` the server sends a `GET`
  without a body to the new URL today, and takes a `2xx` for a delivery. v0.9.0 counts
  such an answer as a failed attempt. If a receiver of yours redirects, name the final
  URL as the `webhook` before you upgrade
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- From v0.9.0 a task that has not ended by its
  [absolute deadline](https://github.com/osvaldoandrade/codeq/blob/main/docs/absolute-expiry.md)
  calls its `webhook`, with the new status `EXPIRED`. Today it calls nobody. The body
  of every callback also gets new fields. Before you upgrade, let your receivers accept
  a status and fields that they do not know
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- From v0.9.0 the server sends the callback to the `webhook` of a task or a schedule
  until the receiver answers `2xx`, for up to 24 hours. Today it gives up after five
  attempts, about half a minute after the end of the task. So a callback can arrive
  hours later, and a receiver that keeps refusing one gets it about 70 times in a day:
  answer `2xx` to a callback that you do not want. Without a setting of yours
  `resultWebhookMaxAttempts` is `0` then, which means no limit, and
  `resultWebhookMaxBackoffSeconds` is 1800 instead of 60. A value that you have set
  stays, also one that came with `deploy/config/codeq.example.yml`. To keep five
  attempts, set `resultWebhookMaxAttempts` to `5`
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- From v0.9.0 a node has at most 64 callbacks on their way to one host and port at the
  same time, and 256 in all. Today there is no limit. The others wait, so let a
  receiver answer first and do its work afterwards
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- From v0.9.0 the field `artifacts` of a callback is always a list. Today it is `null`
  for a single result without artifacts. And a callback that arrives after the absolute
  deadline of its task has no `result`, `error`, `artifacts` or `metadata`, because
  nothing of a task is kept past its deadline
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- From v0.9.0 `codeq_webhook_deliveries_total{kind="task_result",outcome="failure"}`
  counts a callback when the server gives it up, which can be a day after the end of
  the task. An alert on it, such as `CodeqWebhookFailureRate`, comes that late. v0.9.0
  has a metric for the age of the oldest callback that has not arrived
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
