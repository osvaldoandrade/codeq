- From v0.6.0 every non-2xx HTTP response has the body
  `{"error": "<code>", "message": "<text>"}`. `error` stays a string. Today
  it is sometimes a code and sometimes a sentence; it becomes a stable
  `snake_case` code, one per failure and with one status each, and the text
  for people moves to `message`. Some statuses are corrected: heartbeat and
  abandon on an unknown task answer `404`, where they answer `500` today.
  A client that matches the text of `error` should match the code, and one
  that reads that `500` as "the task is gone" should accept `404`. The codes
  are listed in
  [ADR 0017](https://github.com/osvaldoandrade/codeq/blob/main/docs/adr/0017-v1-contract.md)
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
