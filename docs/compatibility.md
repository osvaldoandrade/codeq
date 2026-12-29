# Compatibility

What stays as it is when you upgrade codeQ, what a release may add, and what you cannot
rely on. This page is for whoever runs codeQ, calls it, or builds a program with it.

From v1.0.0 on, codeQ follows [semantic versioning](https://semver.org/spec/v2.0.0.html):

| Release | Example | What it brings |
|---|---|---|
| Patch | 1.2.3 to 1.2.4 | Fixes |
| Minor | 1.2 to 1.3 | Additions as well. It can [deprecate](#how-something-goes-away) something, which goes on working |
| Major | 1.x to 2.0 | It can remove what a release of 1.x has deprecated |

So a client, a program, a configuration or a script that works with one release works with
every later one of the same major version. A [security hole](#fixes) is the only
exception. [ADR 0017](adr/0017-v1-contract.md) has the decision behind this.

It does not hold the other way round: a newer client can ask for something that an older
server does not have. Upgrade the servers first, and then the programs and the command
line.

- [The HTTP API](#the-http-api), [the gRPC streams](#the-grpc-streams) and
  [callbacks](#callbacks)
- [The Go packages](#the-go-packages)
- [Settings and the Helm chart](#settings-and-the-helm-chart),
  [the command line](#the-command-line) and [metrics](#metrics)
- [Data and upgrades](#data-and-upgrades)
- [How something goes away](#how-something-goes-away), and which releases get
  [fixes](#fixes)
- [What is not covered](#what-is-not-covered)

## The HTTP API

[The OpenAPI document](api.md) is the promise. The routes in it stay, the fields with their
types and their meaning, the statuses, the error codes, and the
[scopes](security/scopes.md) that open each route.

A minor release may add

- a route,
- an optional field or parameter of a request,
- a field or a header of an answer,
- an error code, and a value of an `enum` in an answer,

and it may raise a limit.

So a client ignores a field that it does not know and accepts such a value, treats an
error code that it does not know by its HTTP status, and does not check answers against
the limits. [What a client has to expect](api.md#what-a-client-has-to-expect) says how a
generated client does that.

These are no promise:

- What the server does with something that the document does not have: an unknown field or
  query parameter, or a field name in another letter case. Most routes ignore an unknown
  name today. A later release can refuse it or give it a meaning.
- The text in `message`.
- What is in a `nextCursor`. Send it back as it is, and do not keep it.
- The routes under `/v1/codeq/admin/cluster/node`, which are for the nodes of a cluster.

Two things can look like mistakes. They are meant, and they stay:

- **The last `PUT` wins.** A `PUT` of a topic, a subscription or a schedule replaces what
  is there, whoever has changed it in the meantime. The server does not ask which version
  you have seen.
- **A task without a payload.** A create whose `payload` is missing or `null` is refused.
  An item of a batch can do without one, unless it has `expiresAt`, and its task has the
  payload `null`.

## The gRPC streams

[Two `.proto` files](streams.md#the-two-services) are the promise, with the packages
`codeq.worker.v1` and `codeq.producer.v1`. Their services, messages and fields stay, with
their names, numbers and types, and so do the error codes. A minor release adds messages,
fields and codes, and changes none. A client ignores an event and a field that it does not
know.

## Callbacks

[The event](callbacks.md#the-event), its headers and the way it is signed stay. A minor
release may add fields, headers and types of events. A receiver ignores what it does not
know, and answers an event of an unknown type with a `2xx`.

When the attempts come is no promise.

## The Go packages

These packages are for the programs of others:

| Package | What a program does with it |
|---|---|
| `pkg/producerclient`, `pkg/workerclient`, `pkg/adminclient` | It creates tasks, runs them, or administers a server ([Go SDK](../README.md#go-sdk)) |
| `pkg/domain` | It reads the types of these clients, and compares their errors |
| `pkg/server`, `pkg/config` | It is a codeQ server with something of its own compiled in |
| `pkg/auth`, `pkg/auth/jwks`, `pkg/auth/multi`, `pkg/auth/static` | It has [an authentication of its own](../README.md#a-server-with-your-own-authentication) in that server |
| `pkg/api/codeq/producer/v1`, `pkg/api/codeq/worker/v1` | It speaks [the streams](streams.md) without one of the clients |

A program that builds with one release builds with the later ones and does the same, if it
keeps to three rules:

- It names the fields in a literal, as in `producerclient.Config{HTTPBaseURL: url}`,
  because a struct can get more fields.
- It has a `default` where it looks at the values of a type such as `domain.TaskStatus`,
  because there can be more of them.
- It compares errors with `errors.Is` and `errors.As`, because their texts can change.

An interface that a program implements, such as `auth.Validator`, gets no new method.

The two packages under `pkg/api` are generated. Their messages, fields and clients stay.
The rest of them belongs to the generators, and changes with them.

## Settings and the Helm chart

These stay:

- the names of the [settings](../deploy/config/README.md), their variables in the
  environment, and the values that they take;
- the values of the [Helm chart](../helm/codeq/README.md), and
  [the names](../helm/codeq/README.md#names) of the objects that it makes;
- the command line of the server: `--validate`, `restore` with its flags, and their exit
  statuses.

A minor release may add settings. It changes a default only when everything that works
goes on working, and the [changelog](../CHANGELOG.md) says so under "Changed".

A setting that a major release has removed does not go unnoticed: the server does not start
with it, in the file or in the environment, and the message says what to do.

What `codeq install` writes can change. What it has written for you works on, because the
settings in it do.

## The command line

The [commands](cli.md#commands) and their flags stay, their variables, the exit status, and
what a command prints with `-o json` and `-o yaml`. It prints the answer of the server
then, so a minor release can add fields to it, as in [the API](#the-http-api). It may also
add commands and flags. A newer command line reads the profiles that an older one has
written.

What a command prints for people is no promise: a table can get another column, and a
message other words.

## Metrics

A [metric](observability.md) whose name begins with `codeq_` keeps its name, its type, its
labels and its meaning. A minor release may add metrics, and values of a label.

These are no promise:

- The bounds of the buckets of a histogram.
- The metrics with other names, which come from the libraries of Go and Prometheus.
- [The alert rules and the dashboard](../deploy/observability). They change with the
  server, so take the ones of the release that you run.

## Data and upgrades

- **One minor release at a time.** Each release opens the data of the minor release before
  it. From 1.2 you go to 1.3 and then to 1.4, whatever their patch releases. v1.0 comes
  after v0.9.
- **No pause in a cluster.** Two adjacent minor releases work together while you upgrade
  one node after the other.
- **A way back.** You can return to the release before until the
  [cluster version](upgrading.md#the-cluster-version) has risen past it.
- **Backups.** The release that has written a [backup](recovery.md) can restore it, and so
  can the next minor release.

[Upgrading a cluster](upgrading.md) has the steps. The files in the data directory are for
codeQ alone, and their format can change in any release.

## How something goes away

Only a major release removes something. At least one minor release before it has called it
deprecated and has said what to use in its place. Until the major release it works as
before. This is where you see it:

| Where | What you see |
|---|---|
| In the [changelog](../CHANGELOG.md) | An entry under "Deprecated" |
| In the OpenAPI document | `deprecated: true`. Each answer of a deprecated operation has the header `Deprecation` |
| In the `.proto` files | The option `deprecated = true` |
| In Go | A comment that begins with `Deprecated:`. Editors and linters report the use of the name |
| With a setting | A warning when the server starts, and from `codeq-server --validate` |
| On the command line | A warning on the standard error |

A Go program that uses a deprecated name builds as long as you like: in Go a new major
version has a new import path.

[UPGRADING.md](../UPGRADING.md) has what each release has removed, and what to do.

Before v1.0.0 a minor release could remove things too. The release before it had announced
them in UPGRADING.md, under "What the next release will change". That is how v0.9.0
announced what v1.0.0 has removed. v1.0.0 itself has nothing that is deprecated.

## Fixes

The latest minor release and the one before it get fixes, as the
[security policy](../SECURITY.md#versions-that-get-fixes) says. For an older one, the fix
is an upgrade.

A fix for a security hole can break what depends on the hole, in a patch release too. The
changelog says then what breaks and what to do.

## What is not covered

- The packages under `internal/`, which no other program can import, and the programs in
  `examples/`, which are there to be copied.
- The lines of the log, with their fields. What an administrator has changed is in the
  [audit trail](audit.md), which belongs to the HTTP API.
- The pages of the [web console](console.md): their markup, their scripts and the files
  that they load.
- The figures of the benchmarks.
- The versions of Go, Kubernetes and Helm that a release needs. A minor release can need
  newer ones, and the changelog says so.
- Builds of `main`, and what a release candidate has added: the next candidate can change
  it. The data of a candidate is another matter, and
  [Upgrading a cluster](upgrading.md) says how far a candidate keeps it.
- What none of the pages describe. If you depend on something like that, open an
  [issue](https://github.com/osvaldoandrade/codeq/issues), and the pages will say whether
  it stays.
