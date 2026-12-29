- The gauge `codeq_queue_depth` is gone, as v0.8.0 announced. Use
  `sum by (command) (codeq_queue_tasks{state="ready"})`, which has the same numbers and
  is there since v0.8.0. Look for the old name in your dashboards and alerts before you
  upgrade, because an alert on a metric that does not exist never fires
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
