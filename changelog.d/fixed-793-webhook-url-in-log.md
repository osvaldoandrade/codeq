- The log and the traces no longer hold the URL of a webhook that cannot be
  reached, which can carry credentials in its path or its query. A result
  callback that was given up logged the whole URL, and the error of every failed
  attempt, in the log line of a queue-ready notification and in the spans of
  both, repeated it. They name the host now and say in fixed words what went
  wrong, such as "connection refused" or "no answer in time". If you keep logs or
  traces of failed callbacks for long, look for such URLs and replace the
  credentials they show
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
