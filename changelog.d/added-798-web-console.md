- codeQ has a web console at `/console/`, on the port of the API. It shows the queues
  with what holds each of them up, their tasks with payload, error and attempts, the
  dead letters, the callbacks that have not arrived, the schedules, the topics with their
  subscriptions, the audit trail and the members of a cluster. It pauses, resumes and
  purges queues, requeues, cancels and deletes tasks, sends callbacks again, and edits
  schedules, policies and subscriptions. It is part of the binary, loads nothing from
  another server, and works with the token of the person who uses it, so it can do what
  that token may do in the API.
  [docs/console.md](https://github.com/osvaldoandrade/codeq/blob/main/docs/console.md)
  describes it ([#798](https://github.com/osvaldoandrade/codeq/issues/798)).
- The console is off until you set `console.enabled: true` (`CONSOLE_ENABLED`). v0.8.x
  refuses a configuration file with a key it does not know: set it once every node runs
  v0.9.0, and remove it before a node goes back. The environment variable does no harm
  there ([#798](https://github.com/osvaldoandrade/codeq/issues/798)).
- `GET /v1/codeq/whoami` tells what a token says about its holder: the subject, the
  tenant, the scopes, the event types and when it ends. Every valid token may ask, of a
  producer as well as of a worker
  ([#798](https://github.com/osvaldoandrade/codeq/issues/798)).
