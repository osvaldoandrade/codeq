- The Go package `pkg/adminclient` is new. It administers a server over HTTP: topics and
  their subscriptions, schedules, queues and their tasks, dead letters, callbacks that have
  not arrived, the audit trail, the members of a cluster, and backups. A list comes one
  page at a time, or as a loop over all pages. The client sends a request again when a node
  does not answer or none leads, unless that could do something twice. `Backup` checks the
  backup while it writes it
  ([Go SDK](https://github.com/osvaldoandrade/codeq/blob/main/README.md#administer-a-server),
  [#795](https://github.com/osvaldoandrade/codeq/issues/795)).
