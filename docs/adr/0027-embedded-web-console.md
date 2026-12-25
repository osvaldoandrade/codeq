# ADR 0027: Embedded web console

- **Status**: Accepted
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: [roadmap to 1.0](../roadmap-1.0.md) item U1

## Context

Operating codeQ means writing `curl` commands against the admin routes.
The CLI covers a small part of them: it can create and read a task and
show the statistics of one queue, and has no command for topics,
schedules, the dead-letter routes or task listings. During an incident an
operator wants to see which queues are deep, open a failed task, read its
error and requeue it, without composing requests by hand. Servers of this
kind usually ship a console for that.

Three properties of the project constrain a console:

- codeQ is one binary with no external services to operate, and a console
  that needs its own deployment would break that.
- The repository builds with the Go toolchain alone. The non-Go SDKs and
  example applications were removed in May 2026 (pull requests #596 to
  #603).
- Callers are identified by bearer tokens from an external identity
  provider, and every permission is expressed in the token (ADR 0018).

## Decision

**The server can serve a console at `/console`.** It is off by default and
enabled with `console.enabled: true`.

**It is built with Go templates and a small amount of plain JavaScript and
CSS, embedded in the binary with `embed`.** There is no Node toolchain, no
bundler and no asset fetched from another origin, so it works in an
isolated network. Pages are served with a content security policy of
`default-src 'self'`.

**The console is a client of the public API and nothing else.** The
browser calls the `/v1/codeq` routes described in the OpenAPI document
(ADR 0017) with the user's token. The console handlers serve pages and
static files; they read and change nothing themselves. There is therefore
one authorization model, the one the API already enforces, and whatever
the console can do, a script can do.

**Sign-in is a bearer token.** The user pastes a token, which is kept in
`sessionStorage` and sent in the `Authorization` header. No cookie is
set, so there is no session to forge across sites, and closing the tab
ends the session. Sign-in through the identity provider (authorization
code with PKCE) can be added later behind `console.oidc.*`.

**Views for a tenant**, each limited by the scopes of the token:

| View | Shows | Actions |
|---|---|---|
| Queues | Depth by state, age of the oldest ready task, tasks in progress, caps, paused | Pause, resume, purge |
| Tasks | List by state; payload, metadata, progress, attempt log and result of one task | Cancel, requeue, delete |
| Dead letters | Failed tasks of a queue with their errors | Requeue one or all |
| Schedules | Rule, next and last run | Pause, run now, edit |
| Topics | Policy, subscriptions | Edit policy, add or remove a subscription |
| Callbacks | Deliveries that failed | Redeliver |
| Audit | Administrative actions, who and when | — |

**Views for an operator**, which need `codeq:operator`: cluster members,
the leader and applied index of each shard, the build and cluster version
of each node, storage use and the state of the disk guard.

**Destructive actions ask for confirmation** by typing the name of the
queue or task. They go through the API like any other call, so the audit
trail (roadmap item O8) records them.

**The console makes no request outside its own origin**: no analytics, no
fonts, no update check.

The console depends on routes from other roadmap items: pause and purge
(Q2), listings of finished tasks (Q9), the audit trail (O8), the OpenAPI
document (C1) and the read-only scope `codeq:queues:read` (D9). It ships
after them.

## Consequences

- An operator can run the common incident tasks from a browser, with the
  same binary and the same token.
- The console cannot show or do what the API does not offer. A missing
  view is a missing route, which keeps the API complete.
- The repository stays buildable with Go alone.
- A hand-written interface without a framework is plainer than a
  single-page application and takes more care to keep consistent.
- A token in `sessionStorage` can be read by script running in the page.
  The content security policy and the absence of third-party code are what
  keep that acceptable; both are tested.
- The console is new public surface: once enabled, `/console` must be
  exposed with the same care as the API.

## Alternatives considered

- **A single-page application built with a JavaScript framework and
  embedded as built assets**: a richer interface, at the price of a Node
  toolchain, a dependency tree to audit, and either built files in git or
  a build step in every release.
- **A separate console project and container**: it can use any stack, and
  it is a second thing to deploy and to keep in step with the server.
- **Dashboards only**: Grafana shows depth and rates and cannot requeue a
  task.
- **A terminal interface in the CLI**: worth having for those who live in
  a shell, and it does not replace a page that someone on call can open
  from a link in an alert.
- **Handlers that call internal services directly**: fewer requests, and
  a second path to the data that must repeat every authorization rule.

## Open questions, settled

Settled on 2026-12-25, when the roadmap was started. They hold unless a later
ADR changes them.

1. Off by default (proposed), or on when the server listens on loopback
   only?

   *Answer*: Off by default everywhere. What is exposed is a decision of the
   operator.

2. Is sign-in through the identity provider needed for 1.0, or is a
   pasted token enough?

   *Answer*: A pasted token is enough for 1.0.

3. Should the console be compiled out with a build tag for those who do
   not want it in the binary?

   *Answer*: No. It is small, and off unless enabled.

## References

- ADR 0017 (OpenAPI as the description the console calls).
- ADR 0018 (scopes, including `codeq:operator` and `codeq:queues:read`).
- ADR 0020, ADR 0023, ADR 0026 (the routes behind the views).
