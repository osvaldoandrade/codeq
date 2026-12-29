- The event that the server posts to the `webhook` of a task (`taskEnded` in the OpenAPI
  document) no longer has the fields `taskId`, `eventType`, `status` and `completedAt`.
  This concerns you if a receiver of yours reads one of them at the top of the body, as
  every receiver written for v0.8 or an older release does. Let it read `task.id`,
  `task.command`, `task.status` and `occurredAt` instead, and do so before you upgrade:
  v0.9.0 sends both. `result`, `error` and `artifacts` stay where they are
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- An event is made when its task ends, and every attempt sends it as it was made. So a
  receiver gets events with the four old fields and without them during the upgrade, and
  afterwards the old ones that were still on their way, for a day by default. One that was
  given up on v0.9.0 has them too when an administrator has it sent again. A receiver that
  reads the new fields understands all of them
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
