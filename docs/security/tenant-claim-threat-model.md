# Tenant claim threat model

Scope: validated token to tenant-scoped HTTP/gRPC queue access. Protected assets
are task payloads, results, QueueTopic policies, rate limits, and
physical tenant prefixes. Trust changes at token producer to validator,
validator to claim resolver, and resolved tenant to storage/provider keys.

## STRIDE and abuse cases

| Threat | Abuse case | Control | Evidence |
| --- | --- | --- | --- |
| Spoofing | attacker signs with another key, issuer, or audience | configured JWKS signature, issuer, audience, and expiry validation | JWKS validator tests |
| Tampering | token contains `tid=payments` and a legacy alias for another tenant | all supplied aliases must agree exactly after trimming | conflict/property/fuzz tests |
| Repudiation | transport resolves the same token differently | one resolver for HTTP, producer gRPC, and worker gRPC | compile and compatibility matrix |
| Information disclosure | malformed tenant escapes a key prefix or selects an empty/global scope | DNS-label validation; missing/malformed values fail closed before handlers | unsafe/missing claim tests |
| Denial of service | oversized or unexpected claim types trigger parser failure | bounded JWT parsing plus type checks; resolver never reflects raw values | fuzz tests |
| Denial of service | unauthenticated tokens with random `kid`s, or many requests at cache expiry, drive JWKS fetches to the identity provider | whole-set cache; one shared refresh at a time; at most one refresh attempt per 30 s per key-set URL for any cause (the producer and worker validators of a process share one cache); unknown `kid`s negatively cached until the next permitted attempt; refresh-ahead in the background; JWKS body ≤ 1 MiB, token ≤ 64 KiB; JWKS redirects ≤ 3 and only within the configured origin (scheme, host, port); a token whose unverified `iss`/`aud` name another issuer or audience is 401 before any key lookup, on every path, and starts or waits for no refresh; otherwise unverified claims only turn an unknown-`kid` 401 into 503, and only with an `iat` from the key set's fetch time minus 5 s to now plus 5 s; they never start a fetch (ADR 0014) | `TestConcurrentUnknownKidsFetchAtMostOncePerInterval`, `TestColdStartFailureIs503WithoutLeakingDetails`, `TestUnknownKidIssuedAfterFetchIsRetryable`, `TestUnknownKidForeignIssuerOrAudienceIsRefused`, `TestForeignTokenIsRefusedOnEveryUnavailablePath`, `TestForeignTokenStartsNoRefresh`, `TestScopedValidatorsShareOneKeySetCachePerURL`, `TestJWKSRedirectsStayOnTheConfiguredOrigin` |
| Spoofing (residual) | a signing key removed upstream keeps verifying after its removal | only keys from a successfully fetched set are trusted; a well-formed refresh replaces the whole set at once, even when empty. Identity provider answering: the key verifies for < 6 min after the last fetch that listed it, busy or idle (a set ≥ 6 min old is used only after a refresh attempt failed). Identity provider unreachable: at most 15 min after that fetch, then 503 until a refresh succeeds. RSA ≥ 2048 bits, RS256/384/512 only, `exp` required with zero leeway | `TestIdleValidatorRefusesRemovedKeyPastGrace`, `TestRemovedKeyRefusedAtEveryAgePastGrace`, `TestPastGraceStaleSetOnlyAfterFailedRefresh`, `TestRotationAcceptsNewKidAndDropsRemovedKid`, `TestAuthoritativeEmptySetRevokesEveryKey`, `TestStallKeepsLastGoodSetWithinBoundThen503`; outage window is an accepted residual, ADR 0014 |
| Information disclosure | a 401 body or gRPC status echoes validator errors (JWKS URL, dial errors, issuer values) | fixed bodies: `unauthorized` with a fixed message (401) or `auth_unavailable` (503 + `Retry-After`); gRPC `Unauthenticated`, `PermissionDenied` and `Unavailable` with fixed messages; refresh logs and metrics carry only fixed outcomes and ages | `TestAuthFailuresUseFixedBodiesAndDistinctStatuses`, `TestAWorkerIsToldWhatItsTokenLacks`, `internal/server/grpc/ending` tests |
| Elevation of privilege | subject fallback overrides a bad alias | fallback only when every supported alias is absent | blank/non-string tests |
| Information disclosure | any token reads another tenant's task or result by ID | task reads require `task.tenantId` equal to the resolved tenant; foreign and missing tasks answer identically | binding-scope e2e and controller tests |
| Elevation of privilege | a binding-scoped workload token reaches admin, another topic, webhooks, gRPC streams or worker promotion | ADR 0003 claim contract and route allow-list | binding-scope unit, middleware and e2e tests |
| Information disclosure | any token reuses another tenant's `idempotencyKey` and receives that tenant's task (payload, `tenantId`) | every stored key carries the tenant of the token: `tid\x00key`, and `tid\x00eventType\x00key` for Publish binding tokens; NUL is refused in client keys, so no caller writes a component boundary; a replay requires `task.tenantId` equal to the caller's tenant and, for a binding token, the token's command; a key as v0.5.15 stored it, without a tenant, names no task any more | key-form tests and fuzz in `internal/core/task`, Pebble repository tests, controller tests, idempotency e2e on the production router |
| Information disclosure | a follower forwards the bearer token to a host chosen by a request or a stale/forged leader hint (SSRF) | target must be the address of another node in `RAFT_PEER_HTTP_ADDRS` or, for a node that is not named there, in its member record, which takes `codeq:operator` to write; malformed peers excluded; no environment proxy; no redirects followed | leaderforward unit tests (unconfigured, trailing slash, self, empty, malformed, redirect) |
| Spoofing / elevation of privilege | client sends `X-CodeQ-Forwarded` to skip checks on the leader | the header carries no authority; the leader re-runs authentication, the binding allow-list and controller rules; on a follower it only yields 503 | three-voter test: forged header with bad token is 401, cross-tenant heartbeat is `not_lease_owner` |
| Denial of service | forwarding loop or amplification between voters | one hop only: a forwarded request is never forwarded again (503 `leader_unavailable`, `Retry-After: 1`); per-request timeout 10 s (claims `waitSeconds` + 10 s) | loop tests on single, batch and claim routes |
| Tampering (duplication) | a follower answers a forward that reached the leader and then timed out or broke with a retryable 503, and the client's retry duplicates an already-applied create | only failures before the transport accepted the whole request are 503 + `Retry-After`; after that, 504 `leader_forward_timeout` / 502 `leader_forward_interrupted` without `Retry-After`; the transport never re-sends a written non-idempotent request; retries use a tenant-bound `idempotencyKey` | leaderforward unit tests (sent-then-timeout, sent-then-reset, stalled mid-body stays 503, exactly one leader call), three-voter leader-loss test |
| Denial of service | large bodies buffered for replay | every node refuses a body over `limits.maxBodyBytes` (1 MiB by default, at most 16 MiB in Raft mode) before it buffers it, with 413 `payload_too_large`; unauthenticated requests are refused before the gate | body-limit unit and cluster tests |
| Denial of service | a tenant floods the queues of a node or the API, with many tokens or over a gRPC stream | quotas bound the waiting tasks of a queue and the schedules and topics of a tenant; one rate limit holds for all tokens of a tenant, over HTTP and on the streams together; `limits.maxReadyPerStream` bounds the claims one worker stream holds open. The quotas and the rate limits are off until an operator sets them | `TestTheCreatesOfATenantShareOneRateE2E`, `TestTheClaimsOfATenantShareOneRateE2E`, `TestAReadyBeyondTheOpenOnesIsRefusedE2E`, quota tests in the Pebble adapter |
| Information disclosure | forwarding logs or metrics leak credentials | one bounded log line per decision without `Authorization`, body or token; metric labels are route templates and fixed results | log-redaction unit test |
| Information disclosure (residual) | the bearer token crosses one more in-cluster HTTP hop (follower to leader) | same trust zone and transport as the existing edge to `codeq:8080` hop; configured peers only | accepted residual, platform ADR-0022 C1.5 |

## Tenant isolation rules

[ADR 0018](../adr/0018-tenant-isolation-and-scopes.md) states the rules. This
table says how the server keeps each one and which tests hold it to it.

| Rule | How it is kept | Evidence |
| --- | --- | --- |
| The tenant of the token is part of every decision; an object of another tenant answers as a missing object does | handlers pass the token's tenant to the services, and a storage operation made for a tenant reads and changes only that tenant's entries. `GET /admin/queues` counts the caller's queues; `POST /admin/tasks/cleanup` removes finished tasks of the caller's tenant and refuses a `before` later than now. The sweep across tenants belongs to the background reaper alone | `tenant_scope` tests of the Pebble adapter, the services and the handlers; tenant-isolation e2e |
| A lease belongs to a worker inside a tenant | heartbeat, progress, abandon, defer, nack and result compare the task's tenant with the caller's first, on HTTP and on the worker stream, so a task of another tenant answers as an unknown task whatever its state. The worker ID that a client sends in `X-Worker-Id`, or in `Hello` on the stream, is a label inside the tenant of its token. A binding-scoped token cannot choose one | Pebble, cluster, service and worker-stream `tenant_scope` tests; tenant-isolation e2e |
| Keys and names a client chooses are scoped by tenant | idempotency keys, deduplication keys, topic names and schedule names are kept per tenant. Task IDs chosen by a client are the one exception, an open question of ADR 0018: a second tenant gets `409 task_id_conflict` and no task data | `internal/core/task` key-form tests, deduplication, topic and schedule tests, idempotency e2e |
| Nothing that widens access depends on a default | the `X-Role` header is honored only with `devAllowRoleHeader`, whatever `env` is, and the server warns at startup while it is on | middleware `role_header` tests; tenant-isolation e2e |

The rules are also checked as a whole. `TestTenantIsolationConformance`
(`internal/bootstrap/server/tenant_conformance_e2e_test.go`) builds the real
server, creates one of every kind of object as one tenant and then calls
every registered route and sends every stream message with valid tokens of a
second tenant, which also presents the first tenant's worker ID. Each answer
must equal, in status and body, the answer of the same call for an object
that does not exist; a `403` passes the same way, when the route refuses the
caller whatever the object is. After every case the first tenant's objects
must read back unchanged.

The suite keeps a table keyed by method and route pattern, and one keyed by
stream message. It fails for a route or a message that has no entry, so
adding one means deciding what another tenant gets from it: add the case to
`isolationCases` or `streamCases` in the same change. A route that carries no
tenant data is listed there as exempt, with the reason, and its answer must
still name nothing of the first tenant.

## Callback destinations

A URL that a client asks the server to call, the `webhook` of a task or a
schedule, passes the outbound policy of `webhooks.allowedSchemes`,
`webhooks.allowedHosts` and
`webhooks.denyPrivateNetworks`. The policy is applied when the URL is
registered, where a refusal answers `400`, and again for every request the
server sends, redirects included. With `denyPrivateNetworks` and no host
allow-list, the address a host name resolved to is checked when the
connection is made, so a name that resolves to a loopback, private,
link-local or unspecified address is not called. `deploy/config/README.md`
describes the settings and their defaults. Evidence: `internal/webhookpolicy`
tests and the webhook-policy e2e.

A [result callback](../callbacks.md) is stored until its receiver has it, and the
policy is applied on every attempt. A stricter policy therefore holds for the
callbacks that are stored already: the ones it refuses are given up. The URL can
hold credentials. No log line, metric or trace has it, and the listing of the
callbacks shows it as the task does, to a token with `codeq:dlq:manage` and for the
tenant of the token only. Evidence:
`TestTheOutboundPolicyHoldsForAStoredCallbackE2E`, the tests of
`internal/application/callbacks` and the tenant isolation conformance suite.

Tenant resolution occurs only after the configured validator accepts the token.
It does not weaken route scopes, worker event types, admin scope, or
storage-level tenant prefixes; idempotent replay is bound to the resolved
tenant (ADR 0003). An administrator remains bound to the resolved tenant on
every route. The one view across tenants, the queue list with
`allTenants=true`, needs `codeq:operator`, which no other scope and no role
includes (ADR 0018, [scopes](scopes.md)).

## Token-producer verification

- JWKS producer tokens expose their raw `jwt.MapClaims` to the resolver after
  issuer, audience, signature, and expiry checks.
- Static tokens expose only operator-configured raw claims and use the same
  resolver; they are not a production identity substitute.
- A token of the producer validator that works on tasks keeps its validated raw
  claims, and the same resolver runs again at the worker boundary. It works by a
  worker scope that it names itself, and its `eventTypes`, when it has the claim,
  restrict the commands it claims. Without the claim it claims every command of
  its own tenant that is not reserved, and nothing of another tenant: the scopes
  say which routes a token may call, never whose tasks.
- Only a token that has no claim `eventTypes` at all is not restricted to a list.
  A claim that is an empty list, or that is no list of strings, restricts the
  token to the commands that are left in it, which may be none; it never reads as
  a token without the claim ([scopes](scopes.md#working-on-tasks), ADR 0030).
- HTTP and both gRPC handshakes reject invalid tenant claims before scheduling,
  claiming, results, or topic administration can execute.

## Review record

The owner waived independent security and peer-review gates and accepted the
documented T4 risk. That waiver is not an independent review or sign-off. No
GCP, Kubernetes, deployment, workload, or production validation is part of this
evidence.
