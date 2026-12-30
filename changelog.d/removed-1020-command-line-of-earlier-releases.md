- `codeq worker start` has no `--wait-seconds` any more. The flag did nothing and gave a
  warning; now it is an unknown flag and the command fails. Delete it from your scripts
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- `codeq task create` sends a negative `--delay-seconds` or `--max-attempts` as it is,
  where it sent none before. The server refuses a negative delay with
  `400 invalid_request`. Leave the flag out when you mean none
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The command line has no advice for a server of another release any more. A `404` with
  `no such route` is printed as the server sent it, without the line that said that the
  server is older than the command
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
