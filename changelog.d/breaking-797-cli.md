- The CLI has no identity service built in. `codeq auth login` asks for the address when
  neither `--iam-base-url`, `CODEQ_IAM_BASE_URL` nor the profile has one, and fails when
  there is nobody to ask. `codeq init` goes on without it. If a script logs in on a new
  machine, let it name the address
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- What a command prints when it fails is another text. It was the answer of the server,
  twice. Now it is one line with the code, the message, the HTTP status and the ID of
  the request, and one more where there is something to do about it. The exit status is
  still `1`. A script that took the JSON out of the text can look for the code alone,
  such as `task_not_found`
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq worker start` needs the scope `codeq:nack` to give a task back, which is what
  it does without `--ack`. It needed `codeq:abandon`. Add the scope to the token before
  you upgrade the CLI
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq worker start` ends with the exit status `1` when the server refuses its token
  or what it asks for, also when that happens while it runs. It went on for ever with a
  warning. If something restarts the command when it fails, give that a pause and an
  alert ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- The CLI follows no redirect of the server or of the identity service, because it would
  take the token or the password along. The error names the address. Set it in
  `--base-url`, in `CODEQ_BASE_URL` or in the profile
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
