# ADR 0029: A release stands alone

- **Status**: Accepted
- **Date**: 2026-12-30
- **Tracks**: issue #1020

## Context

ADR 0017 promises that from 1.0.0 on a release keeps what the releases before
it had, and that what goes is announced one release ahead. ADR 0024 promises
that two adjacent releases work together in one cluster. The tree carries what
these promises need:

- Readers for records and messages in a form that only an earlier release
  wrote, and conversions into the form of today.
- The cluster version. A feature that stores something is written for a
  cluster at its version and for one below it, and is tested on both sides. A
  job of CI builds the release before from its tag and upgrades a cluster from
  it.
- Messages about settings and chart values that are gone, and names in the Go
  packages that are kept for programs of an earlier release.
- Three checks of the build that compare the HTTP API, the `.proto` files and
  the Go packages with the last release.
- A page with a section for every release that says what breaks in it and
  what the next one will change, changelog entries that announce a change one
  release ahead, and a page that says what every later release keeps.

All of it serves an installation that comes from an earlier release, and none
of it one that starts with the release itself. It is code to read, to test and
to keep right with every change. A change to a record, a message or a name
either waits for a release that may make it, or is made next to the old form,
which stays.

## Decision

1. A build reads and writes one form of each record and of each message.
2. A data directory carries the number of its format. A build opens a
   directory with its own number and refuses any other, with a message that
   says so. Nothing is converted.
3. The nodes of a cluster run builds with the same format.
4. No page promises that a later release keeps what an earlier one had. The
   changelog of a release says what it changed.

No check of the build compares the tree with a release. The changelog has the
categories `security`, `breaking`, `added`, `changed`, `removed` and `fixed`,
and `make changelog-release` writes `CHANGELOG.md` and the version of the chart.

This is about earlier releases of codeQ. What other systems send today, such as
the tokens of an identity provider, is read as before.

This record replaces ADR 0017 in what it promises for later releases and in the
notice of one release, and ADR 0024 in the cluster whose nodes run two releases,
with what that needs: the features that wait for the cluster version, and the way
back to the release before. What else the two decided is in the code and stays:
the error codes, the limits, the metadata of a task, the OpenAPI document, the
packages of the streams, and the marker of a data directory, which rule 2 builds
on.

## Consequences

- A release with another data format starts with an empty data directory. A
  build refuses the directory of another format and converts nothing.
- A cluster has nodes of one format. A release with another format is not
  rolled out node by node over the data of the one before.
- Nothing is announced ahead. A client, a program, a configuration or a
  script that works with one release may need a change for the next one, and
  the entries under "Breaking changes" and "Removed" of that release say
  which.
- The changelog says what a release changed, and no other page does.
- A feature is written once, and a record, a message or a name changes in the
  release that needs the change.

## Alternatives considered

- **Keep the promises from 1.0.0 on and remove only what the releases before
  it needed**: the readers, the cluster version and the checks stay in the
  tree, and every later change pays for them again.
- **Convert the data of the release before when a format changes**: a
  conversion is code for an earlier release as well, with tests that need
  that release.

## References

- Issue #1020.
- ADR 0017 and ADR 0024, which this record supersedes.
