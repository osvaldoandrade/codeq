- A stored schedule can always be paused. A `PUT` that only sets `paused` was refused
  with `422` or `400` when the topic of the schedule, `limits.minScheduleIntervalSeconds`
  or the outbound policy no longer allowed what is stored, so one had to delete the
  schedule to stop it. It is checked when it is resumed
  ([#949](https://github.com/osvaldoandrade/codeq/issues/949)).
