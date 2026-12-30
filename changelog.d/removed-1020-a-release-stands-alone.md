- codeQ no longer promises that a later release keeps what an earlier one had.
  `docs/compatibility.md` and `UPGRADING.md` are gone, and no release announces
  a change one release ahead. Before you install a release, read its section in
  the [changelog](https://github.com/osvaldoandrade/codeq/blob/main/CHANGELOG.md):
  the entries under "Breaking changes" and "Removed" say what a client, a
  program or a configuration has to change
  ([ADR 0029](https://github.com/osvaldoandrade/codeq/blob/main/docs/adr/0029-a-release-stands-alone.md),
  [#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The build compares nothing with the last release: `make api-check`,
  `make go-api-check` and `make proto-breaking` are gone, with their steps in
  CI. A changelog fragment has one of the categories `security`, `breaking`,
  `added`, `changed`, `removed` and `fixed`, and `make changelog-check` refuses
  the categories `deprecated` and `upcoming`
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
