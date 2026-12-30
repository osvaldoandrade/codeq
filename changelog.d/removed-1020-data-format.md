- A data directory carries one number, the format of its data, and a build opens a
  directory with its own number only. This release has data format 3. It does not
  open a data directory of v1.0.0-rc.1 or of an earlier release, and those releases
  do not open one of this release: the server stops at its start and says
  `has data format 1 … and this build reads and writes data format 3 only`. Nothing
  is converted, and the refused directory keeps its files as they were. Let the old installation finish its tasks, install this release with
  empty data directories, and create the topics and the schedules again. A release
  with the same data format takes the directories over, node after node as for a
  restart. `GET /version` shows the number as `dataFormatVersion`
  ([Moving to another release](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md),
  [#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- A store that holds data and has no marker is refused as well
  (`holds data and no marker that names its data format`). An earlier release
  adopted such a directory
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- A backup is restored by a build with the data format of the backup.
  `codeq-server restore` refuses any other one
  (`the backup holds data format 1 … and this build reads and writes data format 3 only`),
  and `codeq admin backup` prints `data format` in place of `cluster version`. Restore
  a backup of an earlier release with that release
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The nodes of a cluster run builds with the same data format. Every connection
  between two nodes for Raft begins with the number, and a node ends a connection
  that names another number or none: a build of another data format, v1.0.0-rc.1
  and every earlier release among them, exchanges nothing with a node of this
  release, and both log `codeq_raft_data_format_refused` once for each peer.
  `codeq cluster add` refuses a node with another data format
  (`its build reads and writes data format …`), and a node that is to join a
  cluster of another format stops at its start
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
