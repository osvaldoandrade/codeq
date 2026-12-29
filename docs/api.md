# The HTTP API

[`api/openapi/codeq.v1.yaml`](../api/openapi/codeq.v1.yaml) describes the HTTP
API as an [OpenAPI 3.1](https://spec.openapis.org/oas/v3.1.0.html) document. It
has every route with the scope it needs, its parameters and its body, each
status it answers, and the error codes of that status. It also has the event that
the server posts to the `webhook` of a task, as the webhook `taskEnded`
([Result callbacks](callbacks.md)). The tests of codeQ hold the server to it, so it
says what the server does.

From v0.8.0 on, a release has the document of its version among its files. Take
the one of the server you run, because the file on `main` can be ahead of it:

```bash
curl -fLO https://github.com/osvaldoandrade/codeq/releases/download/v0.8.0/codeq.v1.yaml
```

## Read it as a page

The file can be read as it is, and any tool that knows OpenAPI 3.1 makes a page
of it, or a client. These two need only Docker. Run them in the directory that
has the file.

Swagger UI shows it on <http://localhost:8081>:

```bash
docker run --rm -p 8081:8080 -v "$PWD:/api:ro" -e SWAGGER_JSON=/api/codeq.v1.yaml \
  docker.swagger.io/swaggerapi/swagger-ui
```

Its button "Try it out" does not reach a codeQ server. The server sends no CORS
headers, so a browser refuses to call it from a page of another address.

Redocly writes a single HTML file, `codeq.html`, which a browser opens without
any server:

```bash
docker run --rm -e REDOCLY_TELEMETRY=off -v "$PWD:/spec" redocly/cli \
  build-docs codeq.v1.yaml -o codeq.html --inlineBundle
```

## What a client has to expect

- **New names and values.** Any release can add routes, optional fields of a
  request and fields of an answer or an event, and can send a value that the `enum`
  of the field does not have yet, such as another error code or outcome. Ignore a field
  you do not know, accept a value you do not know, and treat an unknown code by
  its status. A generated client has to do the same. The Go client of OpenAPI
  Generator, for example, refuses such an answer unless you generate it with
  `--additional-properties` set to
  `disallowAdditionalPropertiesIfNotPresent=false,enumUnknownDefaultCase=true`.
- **Higher limits.** Any release can raise a limit of the document: a length, a
  number of items, a largest number. An answer can go up to the new limit then. Do
  not check answers against the limits, and see to it that a generated client does
  not do so either.
- **Breaking changes.** Until 1.0, a change that breaks clients is announced one
  release ahead in [UPGRADING.md](../UPGRADING.md). From 1.0 on, it needs a new
  major version ([ADR 0017](adr/0017-v1-contract.md)). An operation that a later
  release removes is marked as `deprecated`, and each of its answers has a header
  that says so.
- **Misspelled names.** The server refuses an unknown field in six bodies: the
  progress of a task, a topic, a subscription of a topic, a schedule, a new member
  of the cluster and the target of a transfer. Their schemas say so with
  `additionalProperties: false` or `unevaluatedProperties: false`. Elsewhere it
  ignores the field. It also ignores an unknown query parameter, except in the
  lists of the topics, of the subscriptions of a topic and of the audit records.
  When an option seems to have no effect, check the request against the document.
- **Tasks without a payload.** `POST /v1/codeq/tasks` refuses a create whose
  `payload` is missing or `null`, and so it notices a misspelled `payload`. An item
  of `POST /v1/codeq/tasks/batch` can do without one, unless it has `expiresAt`:
  its task has the payload `null`.
- **Refusals outside the schemas.** A request that fits its schema can still be
  over a [limit](limits.md) that the operator lowered, or name a task that is in
  another state. [Errors](errors.md) says which requests to send again.

## What is not in it

- `GET /metrics`, which answers in the text format of Prometheus.
- The page and the files of the [web console](console.md) under `/console`. It uses
  the routes that the document has.
- The routes under `/v1/codeq/admin/cluster/node`, which are the protocol between
  the nodes of a cluster. They can change in any release.
- [The gRPC streams](streams.md) for producers and workers.

## How it stays true

The tests of the server fail

- for a route that is not in the document, and for one that is only there;
- for a field of a body that only one of the two has, and for a query parameter
  that the server does not read;
- for an answer in the end-to-end tests that does not fit its schema, or that has
  a status, an error code or a field that the document does not mention;
- for a callback in these tests with a header or a field that the document does not
  mention, or without one that it promises;
- for a request in these tests that the server accepts and the document does not;
- when the server refuses an example of the document, or the document an example
  of the README or of these pages.

[CONTRIBUTING.md](../CONTRIBUTING.md#changing-the-http-api) says what that means
for a pull request.
