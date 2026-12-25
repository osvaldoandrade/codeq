- A schedule can spread its tasks, choose what happens to missed slots and wait
  for its last task. All three fields are optional, and a schedule without them
  fires as before
  ([#782](https://github.com/osvaldoandrade/codeq/issues/782)):
  - `jitterSeconds` (up to 3600) delays each task by a random time, so that many
    schedules of one slot do not run in the same second.
  - `catchUp` says which slots still fire after nobody led for a while: `none`,
    `one` (the first missed slot, the default) or `all`, up to `max` (10 by
    default, at most 100). There is one task for each slot that fires, also when
    the leader changes again.
  - `overlap: skip` skips a slot while the task of the slot before it is
    unfinished.
- `POST /v1/codeq/admin/schedules/{name}/run` creates one task of a schedule now
  and answers `202` with it. The slots of the schedule do not change, and a
  paused schedule runs too
  ([#782](https://github.com/osvaldoandrade/codeq/issues/782)).
- `GET /v1/codeq/admin/schedules/{name}` shows in `recentRuns` what became of the
  last ten slots and manual runs, and
  `codeq_schedule_fires_total` has the new outcomes `skipped_overlap`, `missed`
  and `manual` ([#782](https://github.com/osvaldoandrade/codeq/issues/782)).
- In the `cron` of a schedule Sunday may be `7` as well as `0`, also in lists and
  ranges (`5-7`), and the name of a schedule may have 200 characters instead of
  63 ([#782](https://github.com/osvaldoandrade/codeq/issues/782)).
- The new setting `limits.minScheduleIntervalSeconds`
  (`LIMITS_MIN_SCHEDULE_INTERVAL_SECONDS`) bounds how often a schedule may fire.
  A `PUT` of a rule with two slots closer together answers `400 invalid_request`;
  schedules already stored keep firing. The default is no bound. v0.6 refuses a
  configuration with this key: set it once every node runs v0.7.0 or later, and
  remove it before a node goes back
  ([#782](https://github.com/osvaldoandrade/codeq/issues/782)).
- These additions are the feature `schedules-v2` of cluster version 2. During a
  rolling upgrade they wait until every node runs v0.7.0: a `PUT` that uses one,
  and a run, answer `503 feature_unavailable` until then, and no history is kept.
  Schedules that use none of them work all along. `docs/schedules.md` describes
  schedules in full
  ([#782](https://github.com/osvaldoandrade/codeq/issues/782)).
