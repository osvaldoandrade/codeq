- `nack` accepts `"backoff": true`: the server chooses the delay from its
  backoff policy (`backoffPolicy`, `backoffBaseSeconds`, `backoffMaxSeconds`)
  and the attempts of the task, as it does for an expired lease, and answers
  the delay it applied. `delaySeconds` must then be absent or 0; otherwise the
  answer is `400 invalid_request`. Without the field nothing changes, and
  `delaySeconds: 0` still makes the task claimable at once. The worker stream
  has `Nack.backoff` and the Go worker client a `NackWithBackoff` result. An
  older node ignores the field and requeues the task without a delay, so use it
  once every node runs v0.6.0
  ([#763](https://github.com/osvaldoandrade/codeq/issues/763)).
