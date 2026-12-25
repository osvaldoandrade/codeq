- A write the server acknowledged reaches the disk shortly after, also when
  nothing else is written. Without `fsyncOnCommit`, the default, it stayed in the
  memory of the process until later writes pushed it out. On a quiet server a
  task that had been acknowledged minutes ago was lost when the process was
  killed, for example for lack of memory, and in a cluster when that happened to
  a majority of the nodes at the same time. A killed process or a power failure
  can now take the writes of about the last 100 ms, or of ten times what a sync
  takes on your disk if that is longer
  ([#837](https://github.com/osvaldoandrade/codeq/issues/837)).
- `syncIntervalMs` in `persistenceConfig` sets how often the server syncs its
  writes in the background, in milliseconds. The default is 100: at most ten
  syncs per second and shard, fewer on a disk that needs more than 10 ms for one,
  and none while nothing is written. `0` turns it off and brings the old behavior
  back. `fsyncOnCommit: true` is still the setting that loses nothing. v0.6.x does
  not start with a configuration that has this key: set it once every node runs
  v0.7.0, and remove it before you go back to v0.6.x
  ([#837](https://github.com/osvaldoandrade/codeq/issues/837)).
- A server whose disk fails a background sync logs
  `codeq_storage_sync_failed` and exits, instead of acknowledging writes it can
  no longer keep. The metrics `codeq_storage_sync_total{outcome}` and
  `codeq_storage_sync_duration_seconds` describe the syncs.
  [Storage safety](https://github.com/osvaldoandrade/codeq/blob/main/docs/storage-safety.md#when-an-acknowledged-write-is-on-the-disk)
  says what each setting can lose
  ([#837](https://github.com/osvaldoandrade/codeq/issues/837)).
