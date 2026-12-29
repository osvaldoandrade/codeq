- The callback to the `webhook` of a task or a schedule is stored by the commit that
  ends the task and sent afterwards. A restart, a crash or a change of the Raft leader
  no longer loses the callbacks that have not arrived: the server delivers them when
  it is back, or the next leader does. A server that is told to stop waits for the
  answers to those on their way, for three seconds at most
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- `GET /v1/codeq/admin/callbacks?state=failed` lists the callbacks that were given
  up after their last attempt, with the reason, and
  `POST /v1/codeq/admin/callbacks/{id}/redeliver` has one sent again.
  `state=pending` lists the ones still on their way. Both routes need the scope
  `codeq:dlq:manage` or `codeq:admin`
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- codeQ sends a callback until the receiver answers `2xx`, for 24 hours at most. It
  used to give up after five attempts, about half a minute after the end of the task.
  `resultWebhookMaxAttempts` is `0` by default now, which sets no limit, and
  `resultWebhookMaxBackoffSeconds` is 1800 instead of 60, so a receiver that is down
  all day gets a callback about 70 times. A value that you have set still counts, also
  one that came with `deploy/config/codeq.example.yml`: delete it to have the new
  default, or set `resultWebhookMaxAttempts` to `5` to keep five attempts
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- The new setting `resultWebhookWindowSeconds` (`RESULT_WEBHOOK_WINDOW_SECONDS`) says
  how long codeQ sends a callback, 86400 seconds by default. v0.8 refuses a
  configuration file with the new key: set it once every node runs v0.9.0, and delete
  it before a node goes back
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- `codeq_webhook_deliveries_total{kind="task_result",outcome="failure"}` counts a
  callback when it is given up, which can be a day after the end of its task, and so
  the alert `CodeqWebhookFailureRate` comes that late. The new alert
  `CodeqCallbacksLate` watches `codeq_callback_oldest_pending_age_seconds` and says
  after 20 minutes that a receiver is down. Load `deploy/observability/alerting-rules.yml`
  again to have it
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- A result callback follows only the redirects `307` and `308`. After a `301`, `302`
  or `303` the server used to send a `GET` without a body to the new URL and to count
  its `2xx` as a delivery. Such an answer is now a failed attempt: name the final URL
  as the `webhook`
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- A node delivers at most 256 callbacks at the same time, and at most 64 to one host
  and port. A receiver that does not answer gets one at a time and does not hold
  back the callbacks to others
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- `codeq_callbacks{shard,state}` and `codeq_callback_oldest_pending_age_seconds{shard}`
  show the callbacks a leader has to deliver, and
  `codeq_callback_attempts_total{outcome}` counts the attempts. For a callback that is
  given up, the log has the event `codeq_callback_given_up` with its ID, its task, the
  host of the receiver and the reason, in place of the line `result callback failed`
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- A backup has the callbacks that were pending. A cluster that is restored from it
  sends them, also the ones that have arrived since, with the same event ID
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- All of this starts at cluster version 4, which a Raft cluster reaches by itself
  once every node runs v0.9.0. Until then the callbacks are kept in memory, the two
  routes answer `503 feature_unavailable`, and a node that restarts for the upgrade
  loses the callbacks it has not delivered, as before
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
