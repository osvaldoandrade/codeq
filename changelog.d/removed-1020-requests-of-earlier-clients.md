- `POST /v1/codeq/tasks/{id}/result` and `POST /v1/codeq/tasks/batch/results` no longer
  refuse an artifact with `contentBase64`. The server does not know the field any more and
  ignores it as any other that it does not know, so an artifact without a `url` is left
  out of the result without a word. A worker that still sends the content of a file has to
  store the file itself and send its `url`
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The `.proto` files of the streams no longer reserve the field numbers of the packages
  `workerpb` and `producerpb`, which earlier releases had. Nothing changes for a client
  that is generated from the files of this release
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
