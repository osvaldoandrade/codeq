- `codeq` has a command for every route of an administrator. `codeq queue` lists,
  pauses, resumes and purges queues. `codeq task` and `codeq dlq` list, cancel, requeue
  and delete tasks. `codeq topic` and `codeq schedule` create, change and delete topics,
  their subscriptions and schedules. `codeq callback` lists the callbacks that have not
  arrived and sends them again, `codeq audit list` shows who has changed what, `codeq
  cluster status` which node leads each shard, and `codeq auth whoami` what a token may
  do. The commands that delete tasks, topics, subscriptions or schedules say what will
  be gone and ask first. In a script they need `--yes`.
  [The command line](https://github.com/osvaldoandrade/codeq/blob/main/docs/cli.md)
  describes them all, with the scope that each one needs
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq apply -f <file>` creates the topics, the subscriptions and the schedules that a
  file describes, or changes them to what it says. It checks the whole file before it
  changes anything, says for each what it did, and stops at the first that the server
  refuses. Running it again changes nothing
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `-o json`, `-o yaml` and `-o table` choose the output of a command. `json` is the
  answer of the server byte for byte, and a list of several pages is one document.
  Without the flag the commands that v0.8.0 has print what they printed there
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq task create` has a flag for every field of a task, such as `--task-id`,
  `--idempotency-key`, `--dedup-key`, `--run-at`, `--delay`, `--expires-at`,
  `--max-attempts`, `--max-deferrals` and `--metadata`
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq topic publish` gives a message to the subscriptions of a topic, and says how many
  of them get it. With `--message-id` you can run it again, and no task is created twice
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `--base-url` takes the addresses of several nodes, with commas between them. When one
  does not answer, `codeq` asks the next
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq version --server` shows the version of the server
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
