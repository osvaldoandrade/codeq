- A Go worker goes on after the server has refused a claim. Each refusal cost it
  a slot for good. Once all were gone it got no more tasks, while its stream stayed
  open and `Run` did not return. In a Raft cluster with one shard, the default,
  that happened to every worker whose node did not lead, and to the others when the
  leader changed. Now a slot asks again after `Config.IdleBackoff`, which doubles up
  to 5 seconds, and a worker goes to work when its node becomes the leader. It logs
  once that it has to wait and once that tasks come again. This is a fix of
  `pkg/workerclient`: build your workers with this version, whatever the version of
  the server is
  ([#860](https://github.com/osvaldoandrade/codeq/issues/860)).
- `workerclient.Client.Run` returns the error `forbidden` when the token lacks the
  scope `codeq:claim`. Such a worker went silent, and now it ends. Give its token
  the scope, see
  [Scopes](https://github.com/osvaldoandrade/codeq/blob/main/docs/security/scopes.md#working-on-tasks)
  ([#860](https://github.com/osvaldoandrade/codeq/issues/860)).
