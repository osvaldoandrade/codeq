# ADR 0030: The scopes of a worker token decide

- **Status**: Accepted
- **Date**: 2026-12-30
- **Tracks**: issue #1025

## Context

Rule 6 of ADR 0018 accepts a token on the worker routes when it carries the
worker scopes and a command grant, the claim `eventTypes`. A valid token without
that claim was refused there, whatever its scopes.

So a worker needed a claim that an identity provider puts into a token in some
of its flows only. The token of an API key carries a subject, a tenant and
scopes. Its scopes say that it may work on tasks, and it could not.

The two things were one question. The scopes of a token say which routes it may
call, and `eventTypes` says which commands a worker may claim. Asking for the
second to answer the first made the claim a second permission to work, next to
the scopes that are that permission.

## Decision

The scopes of a token decide whether it works on tasks. `eventTypes` restricts
the commands it may claim.

| The token | Works on tasks | May claim |
|---|---|---|
| has `eventTypes` with a command or `*` | as before | as before: what the list allows |
| has `eventTypes` that names nothing (empty, blanks, or not a list) | no, `403` | nothing, as before |
| has no `eventTypes` and names a worker scope | yes | every command that is not reserved; it names the commands in each claim, like a token with `*` |
| has no `eventTypes` and names no worker scope | no, `403` | nothing |

1. **A worker scope is one that the token names.** `codeq:claim`,
   `codeq:heartbeat`, `codeq:abandon`, `codeq:nack` or `codeq:result` is in the
   scopes of the token. What `codeq:admin` and the role `ADMIN` stand for on the
   administrative routes does not count: administering a tenant does not make a
   worker.
2. **Each route asks for its own scope, as before.** So does each message of the
   worker stream, and the rule for the subject of a worker is the same.
3. **A list restricts, an empty one to nothing.** A token that has the claim
   claims the commands in it and no other. A claim that names no command, because
   it is empty, has blank entries only or is no list of strings, grants none.
   Such a token is refused, whatever its scopes.
4. **No claim is no restriction, and only that.** `auth.Claims.EventTypes` is
   `nil` for a token without the claim and a list for every token that has it. A
   validator returns a list whenever the token has the key, also when it cannot
   read the value. A claim that is wrong therefore restricts the token and never
   widens it.
5. **A reserved command takes its name in `eventTypes`.** A token without the
   claim claims no `cf-` command and creates none. What a token may create is
   what its `eventTypes` name, and no scope widens it.
6. **A binding-scoped token and the token of the topic controller are untouched.**
   Each has a contract of its own that names everything it may do (ADR 0003,
   `docs/platform-topic-authority.md`).

`internal/authclaims/worker.go` holds the rule: `HasGrant` says whether a token
may claim anything, `Grant` what, `IsWorker` whether a token of the producer
validator works, and `Lacks` what a token that does not work is told. The worker
routes, the routes that take a producer or a worker, the claim routes and the
worker stream ask these functions, so HTTP and the stream cannot differ.
`commandgrant.Unrestricted` is the grant of a token without the claim: the
wildcard without a list.

A valid token that is no worker's is answered `403 forbidden` with what it lacks:
`the token has no worker scope` without the claim and without a worker scope,
and `the eventTypes of the token name no command` for a claim that names
nothing. The answer `the token has no eventTypes` is gone.

`GET /v1/codeq/whoami` leaves `eventTypes` out for a token without the claim and
answers a list, also an empty one, for a token that has it, so that whoever holds
a token sees which of the two it is.

This amends rule 6 of ADR 0018 and the answer to its third question. A token may
still produce and consume whatever its audience; what makes it a worker is a
worker scope, and the command grant is what `eventTypes` leaves of it.

## Consequences

- An issuer makes a worker with scopes alone. A token with a subject, a tenant
  and worker scopes works on tasks.
- A token with a worker scope and no `eventTypes` works on every command of its
  tenant that is not reserved. Whoever relied on the refusal of such tokens gives
  them an `eventTypes` list, or takes the worker scope away from them.
- A worker that is to work on some commands only gets the list. Nothing else
  holds a worker of a tenant to a part of the commands of that tenant.
- The tenant of a token still says whose tasks it works on. A token without
  `eventTypes` gets nothing of another tenant, and the tenant isolation suite
  runs its worker cases for such a token (ADR 0018 rule 8).
- A provider written against `pkg/auth` returns `nil` in `Claims.EventTypes` only
  for a token that has no such list. One that returned `nil` for an empty list
  would turn a token that may claim nothing into one that may claim everything.
- An empty `eventTypes` and a missing one are different tokens, though both are
  lists without an entry to a program that only looks at the length.

## Alternatives considered

- **Keep the claim as a condition, and have every issuer add it in every flow**:
  the server would go on depending on what a system outside it does, for a
  permission that the scopes already give.
- **A list in the configuration of the server for tokens without the claim**: a
  second place to describe what a token may do, and a default that widens access
  (ADR 0018 rule 7).
- **Let `codeq:admin` stand for the worker scopes too**: an administrator would
  become a worker of every command by a scope that says nothing about work.
- **Read an empty list as no restriction**: an issuer that emptied the list of a
  token, or wrote the claim wrongly, would have widened it.

## References

- Issue #1025.
- ADR 0018 (tenant isolation and scopes), whose rule 6 this record amends.
- ADR 0003 (binding-scoped tokens).
- `docs/security/scopes.md`, "Working on tasks".
