# Contributing to codeQ

Thank you for your interest in contributing to codeQ! This guide will help you get started.

## Table of Contents

- [Code of Conduct](#code-of-conduct)
- [Getting Started](#getting-started)
- [Development Setup](#development-setup)
- [Project Structure](#project-structure)
- [Making Changes](#making-changes)
- [Testing](#testing)
- [Documentation](#documentation)
- [Submitting Changes](#submitting-changes)

## Code of Conduct

We are committed to providing a welcoming and inclusive environment. Please be respectful and constructive in all interactions.

## Getting Started

1. **Fork the repository** on GitHub
2. **Clone your fork** locally:
   ````bash
   git clone https://github.com/YOUR_USERNAME/codeq.git
   cd codeq
   ````

3. **Add upstream remote**:
   ````bash
   git remote add upstream https://github.com/osvaldoandrade/codeq.git
   ````

## Development Setup

### Prerequisites

- **Go**: Version specified in `go.mod` (check with `go version`)
- **Git**: For version control

### Install Dependencies

````bash
go mod download
````

### Build the CLI

````bash
go build -o codeq ./cmd/codeq
./codeq --help
````

### Run Tests

Test the CLI code:

````bash
go test ./internal/cli/...
````

Test all public packages:

````bash
go test ./pkg/...
````

Test every package with `make test-short`. The other suites are under [Testing](#testing).

## Project Structure

````
codeq/
├── api/openapi/          # The HTTP API as an OpenAPI 3.1 document
├── cmd/                  # Thin entrypoints: codeq (CLI) and server
├── pkg/                  # Public Go packages; only server/ imports internal/
│   ├── adminclient/     # Go client for administrators
│   ├── api/             # gRPC stubs of the producer and worker protocols
│   ├── auth/            # Validator interface and providers
│   ├── config/          # Configuration
│   ├── domain/          # Task model shared with clients
│   ├── internal/remote/ # What the three clients have in common
│   ├── producerclient/  # Go client for producers
│   ├── server/          # Entry point that runs a server
│   └── workerclient/    # Go client for workers
├── internal/             # Private implementation
│   ├── core/            # Domain rules; no storage or transport imports
│   ├── application/     # Use-cases
│   ├── services/        # Scheduler, results, callbacks
│   ├── storage/         # Pebble adapter
│   ├── server/          # HTTP handlers, gRPC servers, middleware
│   ├── bootstrap/       # Wiring invoked by cmd/server
│   └── cli/             # CLI commands
├── docs/                 # ADRs and technical notes
├── examples/             # Go programs that use the public packages
├── helm/                 # Helm chart, published with every release
└── npm/                  # NPM package wrapper
````

The dependency direction is one-way and enforced by `depguard`
(`docs/adr/0001-target-architecture.md`): `cmd` → `internal/bootstrap` →
`internal/{server,application,storage}` → `internal/core` → `pkg/domain`.

## Making Changes

### Branch Naming

Use descriptive branch names:

- `feature/add-priority-sorting`
- `fix/claim-timeout-bug`
- `docs/update-api-reference`

### Commit Messages

Follow conventional commits format:

````
<type>(<scope>): <subject>

<body>

<footer>
````

**Types**: `feat`, `fix`, `docs`, `style`, `refactor`, `test`, `chore`

**Example**:
````
feat(cli): add --format json flag to task create

Allows JSON output for scripting and automation.

Closes #123
````

### Code Style

- Follow standard Go formatting (`gofmt`, `goimports`)
- Write clear, self-documenting code
- Add comments for complex logic
- Keep functions focused and concise

### Import Organization

Go imports must be organized in the following order (with blank lines separating groups):

1. **Standard library imports** (e.g., `fmt`, `context`, `io`)
2. **External dependency imports** (e.g., `github.com`, `golang.org`)
3. **Imports of this module** (`github.com/osvaldoandrade/codeq/...`)

Example:
````go
import (
	"context"
	"fmt"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)
````

`make fmt` formats the code and sorts the imports:
````bash
make fmt
````

## Testing

### Test suites

| Command | What it runs |
| --- | --- |
| `make test-short` | Every package, no race detector; the fast local loop. |
| `make test` | The PR gate: race detector, shuffled order, coverage profile. |
| `make test-integration` | Only the end-to-end packages (real HTTP, gRPC, Pebble and Raft). |
| `make bench` | Benchmarks, including the scenarios behind the `bench` build tag. |
| `make test-chaos` | Fault injection on three-node clusters of real server processes; see [docs/resilience.md](docs/resilience.md). |
| `make test-upgrade` | An upgrade from the previous release, node by node, and a rollback, under load; see [docs/upgrading.md](docs/upgrading.md#what-is-tested). Needs the release tags (`git fetch --tags`). |
| `make test-npm` | The script that the npm package installs codeQ with. Needs Node.js. |
| `make proto-breaking` | The `.proto` files next to those of the last release: see [Changing the gRPC API](#changing-the-grpc-api). Needs the release tags. |
| `make go-api-check` | The Go packages under `pkg/` next to those of the last release: see [Changing the Go packages](#changing-the-go-packages). Needs the release tags. |
| `make lint-workflows` | actionlint and shellcheck over the workflows, `install.sh` and `scripts/`. Needs [shellcheck](https://www.shellcheck.net). |
| `make lint-helm` | `helm lint` and `helm template` of the chart with each of its value files. Needs helm. |
| `make test-helm` | The Helm chart in a Kubernetes cluster that it makes with kind and removes again: a three-node cluster through an upgrade, one that was installed with the chart and the image of the last release, another one from plaintext to TLS, and the move from the last chart with a Deployment and back. Needs Docker, helm, kubectl, the network and the release tags; never uses your kubeconfig. |
| `make test-alerts` | `promtool` over the [alert rules](deploy/observability/alerting-rules.yml): when each alert fires and when it does not. Needs Docker. |
| `make test-browser` | The [web console](docs/console.md) in a headless browser, which has a new profile each time and never uses yours. Needs Chrome or Chromium. `CODEQ_PICTURES=<directory>` also writes a picture of every view, in light and dark, wide and narrow. |
| `make fuzz` | Every fuzz target for a short, fixed time. |
| `make cover` | `make test` plus the floors in `.testcoverage.yml`. |

End-to-end tests open a Pebble store under `t.TempDir()`; no external process is required.

### Writing tests

- **Do not sleep to wait for something.** Use `internal/testutil/wait`:
  `wait.Until(t, timeout, "what you wait for", cond)` for a condition and
  `wait.Listening(t, addr)` for a server started in a goroutine. A fixed sleep
  is either too short on a loaded CI runner or wasted time everywhere else.
- **Mark pure tests parallel.** A test that touches no process-wide state
  (environment, global registries, fixed ports) starts with `t.Parallel()`.
  In `internal/bootstrap/server` a test with several nodes starts with
  `parallelCluster(t)` instead, and a test that does touch such state can have
  a process of its own: see `parallel_test.go` there.
- **Performance scenarios carry `//go:build bench`**, so a plain
  `go test ./...` never runs them. Run one with `go test -tags=bench ...`.
- **Fault-injection scenarios carry `//go:build chaos`** for the same
  reason. A change to how the server replicates, leases or retries is run
  against them with `make test-chaos`. The upgrade scenarios use the same
  harness and also carry the tag `upgrade`.
- **The chart is held to the server by `pkg/server/chart_test.go`**, which
  renders it and gives the configuration of every pod to the server. What takes
  a Kubernetes cluster to see carries `//go:build helm` and is in
  `internal/charttest`. It runs commands of the chart's README as they are written
  there, such as those under "Upgrades" and "Moving from the chart of v0.7.0", so
  change the two together. The cluster of the last release is installed with the
  commands under "Install" in the README of that release.
- **What takes a browser to see carries `//go:build browser`** and is in the files
  `console_*_test.go` of `internal/bootstrap/server`. They drive the browser by
  themselves, so the module needs no library for it. A new view of the web console
  also goes into `TestConsoleFitsTheScreen`, which looks at it at five widths.
- **A change to what a node writes into the replicated state is behind the
  cluster version**, because the other nodes may still run the previous release:
  see [For contributors](docs/upgrading.md#for-contributors) and run
  `make test-upgrade`.
- **Files under the paths listed in `.testcoverage.yml` have a coverage
  floor per file.** A new file there needs its tests in the same PR.
- **A test that serves the HTTP API checks it against the document.** Wrap the
  router: `httptest.NewServer(openapi.Check(t, app.Engine))`, with
  `internal/testutil/openapi`. A test that sends an unknown name on purpose says
  so with `Allow`.

### Changing the HTTP API

`api/openapi/codeq.v1.yaml` is the contract of the HTTP API, and
[docs/api.md](docs/api.md) is what its readers are told about it. A pull request
that adds or changes a route changes the document with it. For a new route:

1. Describe it in the document: tag, summary, description, token and scopes,
   parameters, the body with an example, and each status with its error codes.
2. Add the Go types of its bodies to `TestOpenAPIHasTheFieldsOfTheTypes` in the
   package that has them, and what an example needs to exist first to the table
   `before` of `TestOpenAPIExamplesAreAccepted`.
3. Run the tests, which name what is still missing:
   `go test ./internal/testutil/openapi/ ./internal/server/http/...` and
   `go test -run OpenAPI ./internal/bootstrap/server/`.
4. Give it [a command](#changing-the-command-line), or write into `withoutCommand` in
   `internal/cli/transcript_test.go` why it has none.

The end-to-end tests of the route then check its answers against the document.

| Test | What it wants |
| --- | --- |
| `TestOpenAPIDescribesEveryRoute` | every route is in the document, and the document has no other |
| the end-to-end tests, through `openapi.Check` | the document has every status, error code and field that they see, and allows every request that the server accepts |
| the end-to-end tests with an `eventReceiver` | the webhook `taskEnded` has every header and field of the callbacks that they get |
| `TestOpenAPINamesTokensAndScopes` | the operation names the token and the scopes that open the route |
| `TestOpenAPIHasTheFieldsOfTheTypes`, also in the packages of the handlers | a schema has the fields of the Go type it describes |
| `TestOpenAPIParametersAreRead` | the server reads each query parameter of the document: it refuses a wrong value |
| `TestOpenAPIAllowsTheNamesOfTheServer` | the document allows the names that the server takes, and no others |
| `TestNoPatternHoldsALength` | a length stands in `maxLength` and not in a `pattern`, so that longer names are a higher number |
| `TestOpenAPIHasTheErrorCodes` | the codes are the ones of `pkg/domain`, each with its status |
| `TestOpenAPIHasTheAuditActions` | the document has every action of the audit trail |
| `TestOpenAPIExamplesAreAccepted` | the server accepts every example; what has to exist first is in its table `before` |
| `TestDocumentedRequestsFitOpenAPI` | the `curl` examples of the README and of `docs/` fit the document |
| `TestEveryRouteHasACommand` | a command of `codeq` sends every request of the document, with all of its parameters and fields |

The tests notice a success that no request gets, but not a refusal. Give an operation
only the statuses and codes that its handler, or a middleware before it, can answer.

`make api-check` compares the document with the one of the last release, which it
reads from the release tag (`git fetch --tags`). An addition passes, and so does a
higher limit, also in an answer: the document tells clients to expect both. A change
that breaks a client fails, such as a route or a field that is gone, a new required
field, or a value that the server no longer takes. Take it back, and
[deprecate](#deprecating-something) what is in the way. In a major release, announce it
in a `breaking` or `removed` [fragment](#changelog) that names the operation as the
check prints it, like `GET /v1/codeq/admin/queues`.

[oasdiff](https://github.com/oasdiff/oasdiff) finds the changes, and
`internal/tools/changelog/api.go` has those that codeQ judges in another way. The
check does not see a change inside `if`, `then` or `else`, nor one of the names and
values that the parameter `metadata.<key>` allows. When you change a schema there,
decide for yourself whether it breaks a client.

Write for a person who calls the route and has not read the code: a summary, a
description that says what the caller needs, and an example. Do not close the
schema of an answer with `additionalProperties: false`, because a later release
may add fields. The tests report a field that is not described. Say in words what
the server does without a field: generators of clients take one with a `default`
for a field that every request has to send.

### Changing the gRPC API

The `.proto` files under `api/proto` are the contract of the two streams. A release
adds messages and fields to them. It does not remove, rename or change one that the
last release has, because the clients have generated code from it. For something new:

1. Describe it in the `.proto` file, for a person who writes a client and has not read
   the code, and run `make proto`.
2. Run `go test ./internal/server/grpc/...`. It names an event of a client that the
   server or the tests do not know, and an operation or a field of the HTTP API that the
   streams do not have.
3. Run `make proto-breaking`, which compares the files with those of the last release.

### Changing the Go packages

The packages under `pkg/` are for the programs of others, except `pkg/internal`, and
[docs/compatibility.md](docs/compatibility.md#the-go-packages) says what a release keeps
of them. A release adds names, fields of a struct and values of a type. It does not remove
or rename an exported name, change its type, or give a new method to an interface that a
program can implement, because such a program would no longer build. A name that has to
go is [deprecated](#deprecating-something) and waits for a major release.

`make go-api-check` compares the packages with those of the last release, which it reads
from the release tag. [apidiff](https://pkg.go.dev/golang.org/x/exp/cmd/apidiff) finds
the changes. The promise begins with v1.0.0, so the check compares nothing while the last
release is older; `scripts/go-api-check.sh v0.8.0` compares with a release that you name.
It does not see that a function does something else than before. The tests are for that.

### Changing the command line

The commands of `codeq` are in `internal/cli`. For a new one, or a new flag:

1. Write its help: a short text, an example that works as it is, and what each flag does.
2. Add a block to `internal/cli/testdata/commands.txt` with the command and the answers of
   the server, and more blocks for what can go wrong. Let the test complete them, and read
   what they say: `go test ./internal/cli -run TestEveryCommand -update`.
3. Write the help into [docs/cli.md](docs/cli.md):
   `go test ./internal/cli -run TestTheManual -update`.

[docs/compatibility.md](docs/compatibility.md#the-command-line) promises the names, the
flags, the exit statuses and the JSON. Scripts read what a command prints for people too,
so do not change that without a reason: `TestScriptsForV080GoOn` runs the commands of
v0.8.0 and compares with what they printed. Its list `differs` has the differences that
are meant.

### Manual Testing

Test the CLI locally:

````bash
# Build
go build -o codeq ./cmd/codeq

# Initialize config
./codeq init

# Test against local server
./codeq --base-url http://localhost:8080 task create \
  --event TEST_EVENT \
  --payload '{"test": true}'
````

### Performance and Load Testing

codeQ includes a comprehensive load testing framework to validate performance and catch regressions:

**Run k6 load tests** (requires Docker Compose):

````bash
# Start codeQ and dependencies
docker compose \
  -f deploy/docker-compose/local-dev/compose.yaml \
  -f deploy/docker-compose/local-dev/compose.override.yaml \
  up -d

# Run a sustained throughput scenario
docker compose \
  -f deploy/docker-compose/local-dev/compose.yaml \
  -f deploy/docker-compose/local-dev/compose.override.yaml \
  --profile loadtest run --rm k6 run /scripts/01_sustained_throughput.js

# Run with custom parameters
docker compose \
  -f deploy/docker-compose/local-dev/compose.yaml \
  -f deploy/docker-compose/local-dev/compose.override.yaml \
  --profile loadtest run --rm \
  -e RATE=1000 -e DURATION=10m -e WORKER_VUS=200 \
  k6 run /scripts/01_sustained_throughput.js
````

**Run a Go benchmark** (the server and its clients in one process, no Docker):

````bash
go test -tags=bench -run='^$' -bench=BenchmarkHTTP_CreateClaimComplete ./internal/bench
````

See [`loadtest/README.md`](loadtest/README.md) for the scenarios and the benchmarks.

## Documentation

Documentation is critical! Please update relevant docs when making changes:

### When to Update Documentation

- **Adding a feature**: Update `docs/` and the README
- **Changing the CLI**: Update the help text of the command
- **API changes**: Update [`api/openapi/codeq.v1.yaml`](api/openapi/codeq.v1.yaml)
  as [Changing the HTTP API](#changing-the-http-api) says, the README, and
  [`docs/errors.md`](docs/errors.md), [`docs/limits.md`](docs/limits.md) and [`docs/security/scopes.md`](docs/security/scopes.md)
- **Configuration**: Update [`deploy/config/README.md`](deploy/config/README.md) and `deploy/config/codeq.example.yml`

### Documentation Standards

Follow the **Diátaxis** framework:

1. **Tutorials**: Learning-oriented, hands-on lessons
2. **How-to guides**: Problem-oriented, practical steps
3. **Technical reference**: Information-oriented, precise descriptions
4. **Explanation**: Understanding-oriented, clarification

Use:
- Active voice
- Plain English
- Progressive disclosure (high-level first, details second)
- Code examples with expected output

`go test ./internal/testutil/doclinks` finds the links to files and headings that do
not exist.

### Documentation Locations

- `/docs/`: Technical specifications (architecture, API, internals)
- `README.md`: Project overview, quick start
- The [wiki](https://github.com/osvaldoandrade/codeq/wiki): How codeQ works, and why. It is a repository of its own that no pull request reaches, so it links to the documents here and does not repeat them
- Code comments: Implementation details, rationale

## Submitting Changes

### Pull Request Process

1. **Update your branch**:
   ````bash
   git fetch upstream
   git rebase upstream/main
   ````

2. **Push to your fork**:
   ````bash
   git push origin your-branch-name
   ````

3. **Create a Pull Request** on GitHub

4. **Fill out the PR template** with:
   - Clear description of changes
   - Motivation and context
   - Testing performed
   - Documentation updates
   - Screenshots (if UI changes)

### Changelog

A pull request that changes what users or operators see adds one file,
`changelog.d/<category>-<issue>-<slug>.md`, and does not edit `CHANGELOG.md`
or `UPGRADING.md`. Pull requests that land in parallel then never conflict on
the changelog.

- The category is `security`, `breaking`, `added`, `changed`, `deprecated`,
  `removed`, `fixed`, or `upcoming` for a change announced for the next
  release.
- The file holds one or more markdown bullets and no heading. Say what changed
  and, when it matters, what the reader has to do.
- A `breaking` or `removed` fragment about the HTTP API names the operation, like
  `GET /v1/codeq/admin/queues`. `make api-check` looks for that name.
- A change that breaks what [docs/compatibility.md](docs/compatibility.md) covers
  waits for a major release, and until then a `deprecated` fragment
  [announces it](#deprecating-something). The pull request that makes the change has a
  `breaking` or `removed` fragment.
- What else a later release changes for its users, such as the version of
  Kubernetes that it needs, is announced one release ahead with an `upcoming`
  fragment.

`make changelog-check` validates the fragments and is part of `make ci`.
[`changelog.d/README.md`](changelog.d/README.md) has the details.

### Deprecating something

What [docs/compatibility.md](docs/compatibility.md#how-something-goes-away) covers goes
away only in a major release, and only after a minor release has called it deprecated.
Until then it works as before. The pull request that deprecates something says since
which release, and what to use instead, where whoever uses the thing sees it:

| What goes away | Where it says so |
| --- | --- |
| An operation, a parameter or a field of the HTTP API | `deprecated: true` in the document, and `Deprecated: since v1.3.0, use ...` in its description. Each answer of the operation has the headers `Deprecation` and `Link` |
| A name of a package under `pkg/` | `// Deprecated: since v1.3.0, use ...` as the last paragraph of its comment |
| A message or a field of a stream | `deprecated = true` in the `.proto` file, and the same sentence in its comment |
| A setting | `Config.Deprecations` in `pkg/config/deprecations.go` returns it. The server and `codeq-server --validate` warn of it then |
| A command or a flag of `codeq` | The command prints a warning on the standard error, and the help says it too |

It also adds a fragment `deprecated-<issue>-<slug>.md` with the name in backticks, as
somebody would look for it: `GET /v1/codeq/admin/queues`, `priority` or
`producerclient.Client.Produce`.

`TestWhatIsDeprecatedIsAnnounced` in `internal/tools/changelog` fails for a Go name and
for a part of the OpenAPI document that lacks one of the two. Nothing checks the other
three.

### PR Review Criteria

- Code compiles and tests pass
- Changes are focused and scoped
- Code follows style guidelines
- Documentation is updated
- Nothing breaks that [docs/compatibility.md](docs/compatibility.md) covers, except in a
  major release
- Commit history is clean

### CI/CD Checks

The **CI** workflow runs on every pull request to `main` or to a release branch,
and on every commit of both:

- **build**, **test**, **lint**, **coverage**, **vulncheck** and **gosec** are
  `make ci`, with the end-to-end tests of `make test-integration`, `make proto-check`
  and `make proto-breaking`;
- **chaos** and **upgrade** are `make test-chaos` and `make test-upgrade`;
- **browser** is `make test-browser`, and has the pictures of the web console as an
  artifact;
- **scripts** is `make lint-workflows` and `make test-alerts`, and **npm** is
  `make test-npm`;
- **release-build** builds one binary of each kind and the image, the way a
  release does.

Ensure all checks pass before requesting review. A commit is released only when
every job has succeeded on it, so no job of this workflow may be skipped or be
allowed to fail.

The **Chaos (nightly)** workflow runs what takes too long for a pull request, on
`main` once a day and on any branch or tag when somebody starts it. A release needs
it as well; see [The long tests](#the-long-tests).

### Cutting a release

For maintainers. A release `x.y.z` is cut from `main`, and a fix for an older
minor release from its branch `release/x.y`:

1. Build its notes from the fragments:
   ````bash
   make changelog-release VERSION=x.y.z
   ````
   This adds the section of the release to `CHANGELOG.md` and to
   `UPGRADING.md`, deletes the fragments it used, and writes the version into
   `helm/codeq/Chart.yaml`.
   For a minor release, and from 1.0.0 on for each of its candidates, also close
   the cluster version in the golden list of
   `internal/core/clusterversion/features_test.go`: `make ci` fails until it is.
   Then correct the pages of the [wiki](https://github.com/osvaldoandrade/codeq/wiki)
   that describe what the release changes, and the version in its footer: nothing
   fails when they are wrong.
2. Commit the result, open a pull request and merge it.
3. Start [the long tests](#the-long-tests) on that commit, and leave the branch
   there until they are green, which takes about two and a quarter hours:
   ````bash
   gh workflow run chaos-nightly.yml --ref main
   ````
4. Run the **Cut Release** workflow on that branch, with the version:
   ````bash
   gh workflow run cut-release.yml --ref main -f version=x.y.z
   ````
   It checks that `CHANGELOG.md` has the section and that the long tests and CI
   are green on the head of the branch, and waits for a run of CI that has not
   ended. Then it pushes the tag `vx.y.z`, an annotated one, and starts the
   **Release** workflow. A tag that you push by hand starts that workflow too, and
   has to pass the same checks.

A branch has the workflows of the release it starts from. Those of v0.8 do not ask
for the long tests. Those of v0.7.0 are older than this procedure: they do not ask
for a green CI either, and they make every final version the latest one. Before you
release a fix from `release/0.7`, cherry-pick the pull request that closed
[#800](https://github.com/osvaldoandrade/codeq/issues/800) into it.

The Release workflow is one chain. A job starts only when those before it have
succeeded:

| Job | What it does |
| --- | --- |
| `plan` | Reads the commit of the tag and the section of the version in `CHANGELOG.md`, which becomes the text of the release. Without the section the run ends here. |
| `gate` | Needs a run of the long tests and one of CI on exactly this commit, in which every job has succeeded. When CI has not run on it, starts CI on the tag and waits. When the long tests have not, ends and says how to start them, unless the tag says why this release [cannot wait](#the-long-tests). |
| `binaries`, `image` | Build the command and the server for each platform, and the image. The image goes to the registry without a tag. The OpenAPI document of the commit joins the binaries. |
| `chart` | Packages the Helm chart with the version of the release. It is a file of the release from here on, like the binaries. |
| `sbom` | Writes a bill of materials for each binary and for the image. |
| `sign`, `sign-sboms` | Write the checksums and make the signatures and the provenance. There is no key to keep: GitHub vouches for the workflow. |
| `verify` | Checks everything with the commands of [Verifying a release](docs/security/verifying-a-release.md). |
| `draft` | Creates the GitHub release as a draft and attaches the files. |
| `publish` | Gives the image the tags `x.y.z` and `vx.y.z`, publishes the draft, and moves the tag `latest` of the image when this is the highest final version. |
| `install` | Installs the new release with `install.sh`, on Linux and on macOS. |
| `publish-chart` | Pushes the chart to the registry, as `charts/codeq`. |
| `publish-npm` | Publishes the npm package; see [below](#the-npm-package). |

#### The long tests

They are the jobs of the **Chaos (nightly)** workflow
([`docs/resilience.md`](docs/resilience.md) says what they do). Every version needs
them, a release candidate and a fix release too: what they find are lost and
repeated tasks, and a small change can cause those as well as a large one.

- What counts is a run on exactly the commit of the release, with the default
  times. The seed is free. The title of a run says whether it counts: "Long tests",
  or "Long tests with other times". One that the clock has started counts as well.
- `main` can go on while they run: push the commit as the branch `release/x.y`, and
  start both workflows there. If it has gone on already, look for the run of Cut
  Release that ended because of the missing tests: it keeps its commit, so repeat it
  when they are green (`gh run rerun <run>`).
- **They have failed.** Find out why first; the run names the scenario and the seed.
  With a new seed each time, a run can also find a defect that is older than the last
  change. What is wrong in the code is fixed: the release then has another commit, and
  that needs a run of its own. Repeat the run that failed
  (`gh run rerun <run> --failed`, which keeps the seed) only when codeQ is not the
  cause; [these are the cases](docs/resilience.md#when-a-nightly-run-is-red). A new run
  does not help, because with another seed it does not take back what this one has
  found.
- **The release cannot wait.** The fix of a security hole is public from the push on,
  and every hour until the release helps the wrong people. Only for such a release,
  say why it does not wait for the long tests; it still needs a green CI:
  ````bash
  gh workflow run cut-release.yml --ref main -f version=x.y.z -f urgent="a security fix"
  ````
  The reason goes into the message of the tag and into the summary of the release run.
  Everybody can read it there, so it must not describe the hole. Start the long tests
  on the tag right after the release (`gh workflow run chaos-nightly.yml --ref vx.y.z`);
  what they find then is repaired in the next patch release. If they have failed on the
  commit already, this release stops as well, so that somebody looks at it. When what
  they found is no reason to hold the fix back, such as a defect that the last release
  has too, repeat that run: the release goes on while it is running.

#### When a run fails

Nobody gets a release before `publish`, so until there nothing has to be taken
back. Find out what failed, and then run the failed jobs again
(`gh run rerun <run> --failed`). Each job looks at what is there and does the
rest: it completes a draft, keeps an image, a chart and a version on npm that are
published, and changes nothing about a release that is.

- **`gate` says that CI failed.** Look at that run. If the reason is not in the
  code, run its failed jobs again, and then `gate`. If it is in the code, the
  tag is on the wrong commit: delete the tag, fix the code and cut the release
  again.
- **The mistake is in the Release workflow or in `internal/tools/release`.** Fix
  it on `main` and start the workflow there, for the same tag:
  `gh workflow run release.yml --ref main -f tag=vx.y.z`. It still builds the
  source of the tag. The signatures then name `refs/heads/main` in place of the
  tag, so say in the text of the release that this is the ref to verify it with.
  For a fix release, do this on its branch `release/x.y`.
- **`install`, `publish-chart` or `publish-npm` fails again.** The release is out
  by then. What is broken in it is fixed by the next patch release: a version is
  never published twice.

#### Release candidates

A release candidate is a version such as `x.y.z-rc.1`. It is published as a
prerelease and does not become `latest`: the server image keeps that tag on
the last final release. npm gets no version while [its job](#the-npm-package) is
turned off. Once it is on, a candidate goes there under the dist-tag `next`, and
`npm install` without a version still takes the last final one.

Like any version, a candidate needs its own section in `CHANGELOG.md` before it
is cut. The first one uses up the fragments, and the section of the second one
says what came after the first. `make changelog-release VERSION=x.y.z` then puts
the sections of the candidates of `x.y.z` together in that of the final release,
in `CHANGELOG.md` and in `UPGRADING.md`, so the final release needs no fragment
of its own. Read the section before you commit it, and take out what repaired
only a candidate. A few words that you wrote above the changes of a candidate are
left out, and the command prints them.

What 1.0.0 needs besides, and how far that is, is in
[its checklist](docs/release-1.0-checklist.md). Go through it with each of its
candidates.

#### The npm package

The job `publish-npm` runs only when the repository variable `PUBLISH_NPM` is
`true`. It is not set today, so the job is skipped, for a candidate as for a final
release. The run is green all the same, and npm keeps the versions it has.

The job has never published a real release. Turn it on before a candidate rather
than before a final release: whatever is wrong then is under `next`, where only
those find it who ask for it. To turn it on:

1. On npmjs.com, add a trusted publisher in the settings of the package
   `@osvaldoandrade/codeq`: GitHub Actions, the repository
   `osvaldoandrade/codeq` and the workflow `release.yml`. npm drops one that is
   not used within two days, so do this when a release is due.
2. Set the variable: `gh variable set PUBLISH_NPM --body true`.

npm then accepts the package from this workflow alone, and no token has to be
kept: the secret `NPM_TOKEN` can go.

#### Settings of the repository

The workflows cannot turn these on; a maintainer does it once, in the settings
of the repository:

- **Private vulnerability reporting** (under Security). [SECURITY.md](SECURITY.md)
  sends people there.
- **Immutable releases** (under General). GitHub then refuses to change the
  files and the tag of a published release. The Release workflow is made for it:
  it attaches everything while the release is a draft.
- **Read-only permissions for the token of workflows** (under Actions). Every
  workflow here asks for what it needs.
- **The visibility of the packages.** The registry makes a new package private.
  After the first release that publishes it, make `charts/codeq` public in the
  settings of the package, as `codeq-service` is. Later releases keep that.

## Questions?

- Open an [issue](https://github.com/osvaldoandrade/codeq/issues) for bugs or feature requests
- Check existing [discussions](https://github.com/osvaldoandrade/codeq/discussions) for questions

Thank you for contributing! 🎉
