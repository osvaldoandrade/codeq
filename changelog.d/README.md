# Changelog fragments

A pull request that changes what users or operators see adds one file here.
Nobody edits `CHANGELOG.md` in a pull request, so pull requests that land in
parallel do not conflict.

```
changelog.d/<category>-<issue>-<slug>.md
```

- `<category>`: `security`, `breaking`, `added`, `changed`, `deprecated`,
  `removed`, `fixed`, or `upcoming` for a change announced for the next
  release.
- `<issue>`: the number of the issue.
- `<slug>`: a few lowercase words, digits and dashes.

The file holds one or more markdown bullets and nothing else. A bullet starts
with `- `; the lines that continue it start with two spaces.

```markdown
- `defer` gives a task back with a delay and does not count the delivery
  against `maxAttempts`.
```

Write for the person who runs or calls codeQ: what changed and, when it
matters, what they have to do. A `breaking` fragment says what breaks and what
to do about it. A `removed` fragment says what is gone, how to see whether that
concerns the reader, and what to do then. An `upcoming` fragment says what the
next release will change and what to do now. All three also go into
`UPGRADING.md`. A `deprecated` fragment names in backticks what a later major release
removes, like `producerclient.Client.Produce`, and says what to use instead
([how to deprecate something](../CONTRIBUTING.md#deprecating-something)).

A `breaking` or `removed` fragment about the HTTP API names each operation that
it is about, like `GET /v1/codeq/admin/queues`. `make api-check` fails when an
operation breaks its clients and no fragment names it.

Write a link as a whole URL
(`https://github.com/osvaldoandrade/codeq/blob/main/docs/...`): the bullets are
also the text of the release on GitHub, where a relative link leads nowhere.

`make changelog-check` validates the files and is part of `make ci`. At
release time `make changelog-release VERSION=x.y.z` moves them into
`CHANGELOG.md` and `UPGRADING.md`, deletes them, and gives the Helm chart the
version of the release. A final release also takes over the sections of its
candidates, so its section has everything since the final release before it.
