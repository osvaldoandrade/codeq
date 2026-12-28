- The callback to the `webhook` of a task is stored by the commit that ends the
  task and sent afterwards. A restart, a crash or a change of the Raft leader no
  longer loses the callbacks that have not arrived: the server delivers them when
  it is back, or the next leader does
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- `GET /v1/codeq/admin/callbacks?state=failed` lists the callbacks that were given
  up after their last attempt, with the reason, and
  `POST /v1/codeq/admin/callbacks/{id}/redeliver` has one sent again.
  `state=pending` lists the ones still on their way. Both routes need the scope
  `codeq:dlq:manage` or `codeq:admin`
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- The new setting `resultWebhookWindowSeconds` (`RESULT_WEBHOOK_WINDOW_SECONDS`,
  24 hours by default) bounds how long after the end of a task codeQ tries to
  deliver its callback. The number of attempts and the pauses between them have the
  same defaults as before, so a receiver that is down for more than half a minute
  still misses callbacks. Raise `resultWebhookMaxAttempts` and
  `resultWebhookMaxBackoffSeconds` to use the window (`docs/callbacks.md` has an
  example). v0.8 refuses a configuration file with the new key: set it once every
  node runs v0.9.0, and delete it before a node goes back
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
