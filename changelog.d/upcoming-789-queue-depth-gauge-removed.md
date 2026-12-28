- v0.9.0 removes the gauge `codeq_queue_depth`. Look for the name in your own
  dashboards and alerts before you upgrade to it, because an alert on a metric that
  does not exist never fires. `sum by (command) (codeq_queue_tasks{state="ready"})`
  has the same numbers in this release already
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
