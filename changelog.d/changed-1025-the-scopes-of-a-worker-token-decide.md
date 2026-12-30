- The scopes of a token decide whether it works on tasks, and `eventTypes` only
  restricts the commands it may claim. A token that names a worker scope
  (`codeq:claim`, `codeq:heartbeat`, `codeq:abandon`, `codeq:nack` or
  `codeq:result`) and has no claim `eventTypes` was refused on the worker routes
  and on the worker stream. It now works on every command of its tenant that is
  not reserved, and names the commands in each claim, as a token with `*` does. If
  you relied on that refusal, give such tokens an `eventTypes` list, or take the
  worker scope away from them. A token with `eventTypes` claims what its list
  allows, as before, and a reserved `cf-` command still takes a token whose
  `eventTypes` name it. What `codeq:admin` and the role `ADMIN` stand for does not
  count as a worker scope
  ([scopes](https://github.com/osvaldoandrade/codeq/blob/main/docs/security/scopes.md#working-on-tasks),
  [#1025](https://github.com/osvaldoandrade/codeq/issues/1025)).
- A token whose `eventTypes` name no command is refused as before, whatever its
  scopes: an empty list, a list of blank entries, or a claim that is no list, such
  as a string or `null`. Leave the claim out of a token that is to claim every
  command. The message of the `403` is
  `the eventTypes of the token name no command`, and a token without the claim
  that names no worker scope gets `the token has no worker scope`. No answer says
  `the token has no eventTypes` any more
  ([#1025](https://github.com/osvaldoandrade/codeq/issues/1025)).
- `GET /v1/codeq/whoami` leaves `eventTypes` out for a token without that claim,
  and answers a list, also an empty one, for a token that has it. Until now it
  answered `[]` for both. `adminclient.Identity.EventTypes` is `nil` for a token
  without the claim. A provider written against `pkg/auth` returns `nil` in
  `Claims.EventTypes` only for a token that has no such list: `nil` and an empty
  list are different tokens now. The static provider does so for a configuration
  without the key `eventTypes`
  ([#1025](https://github.com/osvaldoandrade/codeq/issues/1025)).
