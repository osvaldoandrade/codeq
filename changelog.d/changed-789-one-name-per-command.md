- In the metrics a queue has one name, however its command is written. `Render` and
  `render` are the same queue and had series of their own each; now both count under
  the one that the server saw first. After a restart it takes the name from the tasks
  that it has, where `codeq_dispatch_parked` had it in lower case
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
