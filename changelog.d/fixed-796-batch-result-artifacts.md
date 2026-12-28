- `POST /v1/codeq/tasks/batch/results` keeps the `artifacts` of each result. It
  answered with success and dropped them, so the producer got the result without them
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- A result lists its `artifacts` in the order of the request. A result that is refused
  for what it says, such as a `FAILED` one without an `error`, leaves no files of its
  inline artifacts behind
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
