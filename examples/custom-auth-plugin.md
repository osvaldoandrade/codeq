# Custom authentication provider

codeQ authenticates producers and workers with a provider chosen in the
configuration (`producerAuthProvider`, `workerAuthProvider`). Three providers
ship with the server: `jwks`, `multi` and `static`. To use your own, build a
server binary that has it compiled in. You do not fork the repository: your
program imports `pkg/auth` and `pkg/server`, registers the provider and calls
`server.Main`.

The program this page describes is [`custom-auth/`](custom-auth). It is built,
vetted and tested with the rest of the repository, and the excerpts below are
taken from it.

## The program

```go
package main

import (
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/server"
)

func main() {
	register()
	server.Main()
}

func register() { auth.RegisterProvider(providerName, newAPIKeyValidator) }
```

`server.Main` is what `cmd/server` calls. It loads the configuration from
`CODEQ_CONFIG_PATH` and the environment, serves the HTTP API and the gRPC
streams, and stops on SIGINT or SIGTERM. The only difference from the stock
binary is the registered provider, which `--validate` knows too: it checks a
configuration that selects the provider and calls its factory.

A program that has a command line or a context of its own calls `server.Run`
and `server.Validate` instead, which is what `server.Main` does. The test of
the example runs the server that way.

In your own module, add the dependency and copy the two files of the example:

```bash
go get github.com/osvaldoandrade/codeq/pkg/server
```

## The provider

A provider is a factory registered under a name. The server calls it once for
producers and once for workers, each time with the JSON of that caller's
configuration key (`producerAuthConfig`, `workerAuthConfig`), and uses the
validator it returns for every request.

```go
// newAPIKeyValidator has the signature of auth.ValidatorFactory.
func newAPIKeyValidator(raw json.RawMessage) (auth.Validator, error) {
	var cfg apiKeyConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("apikey auth: invalid config: %w", err)
	}
	// ... check the configuration and keep what Validate needs ...
	return &apiKeyValidator{owners: owners}, nil
}

// Validate receives the bearer token without the "Bearer " prefix.
func (v *apiKeyValidator) Validate(token string) (*auth.Claims, error) {
	owner, known := v.owners[sha256.Sum256([]byte(token))]
	if !known {
		return nil, auth.ErrInvalidToken
	}
	return &auth.Claims{
		Subject:    owner.Subject,
		Scopes:     owner.Scopes,
		EventTypes: owner.EventTypes,
		Raw:        map[string]any{"tid": owner.Tenant},
	}, nil
}
```

An error from the factory stops the server at startup, and `--validate`
reports it before that. `--validate` promises to open nothing, so a factory
that connects to something should do it when the first token arrives.

What the server reads from the claims:

| Field | Meaning |
|---|---|
| `Subject` | Who the caller is. A worker's subject owns the leases of the tasks it claims, so a worker token without one is refused. |
| `Raw["tid"]` | The tenant every request acts in: 2 to 63 lowercase letters, digits and hyphens, starting with a letter. Set it: without a tenant claim the server takes the subject as the tenant, and a value of another shape is answered `403`. |
| `Scopes` | For a worker, one scope per operation: `codeq:claim`, `codeq:heartbeat` (also progress), `codeq:abandon`, `codeq:nack` (also defer), `codeq:result`, and `codeq:subscribe`, which is [deprecated](../docs/worker-subscriptions.md). For the admin routes, the scope of one group of routes, such as `codeq:schedules:manage`, or `codeq:admin` for all of them. Creating and reading tasks needs none. `pkg/auth` has a constant for each, and [docs/security/scopes.md](../docs/security/scopes.md) lists the routes they open. |
| `EventTypes` | The commands a worker may claim. `*` is every command except the reserved ones that start with `cf-`, which have to be named. A worker token with no scopes or no event types is refused. A key of the producer provider that has both may work too. |

What the error means to the server:

- `auth.ErrInvalidToken`, or any other error: the token was refused. The
  answer is `401` with a fixed body; the error text is not sent to the client.
- `*auth.UnavailableError`: the provider could not decide, for example because
  its key store is down. The answer is `503` with `Retry-After`. Never accept
  a token you could not check.

A validator that waits on something (a database, another service) can also
implement `auth.ContextValidator`, so the wait ends when the request does.

## Run it

Every setting of the stock server applies. These select the provider and give
each kind of caller its keys:

```bash
PORT=8080 \
PERSISTENCE_CONFIG='{"path":"./data"}' \
PRODUCER_AUTH_PROVIDER=apikey \
PRODUCER_AUTH_CONFIG='{"keys":{"producer-key":{"subject":"billing","tenant":"acme","scopes":["codeq:admin"]}}}' \
WORKER_AUTH_PROVIDER=apikey \
WORKER_AUTH_CONFIG='{"keys":{"worker-key":{"subject":"renderer","tenant":"acme","scopes":["codeq:claim","codeq:result"],"eventTypes":["RENDER"]}}}' \
go run ./examples/custom-auth
```

Then:

```bash
# 202: the task is created in the tenant of the key.
curl -X POST http://localhost:8080/v1/codeq/tasks \
  -H 'Authorization: Bearer producer-key' -H 'Content-Type: application/json' \
  -d '{"command":"RENDER","payload":{"frame":1}}'

# 401: the provider does not know the key.
curl -X POST http://localhost:8080/v1/codeq/tasks \
  -H 'Authorization: Bearer another-key' -H 'Content-Type: application/json' \
  -d '{"command":"RENDER","payload":{"frame":1}}'

# 200: the worker key claims the task; its subject holds the lease.
curl -X POST http://localhost:8080/v1/codeq/tasks/claim \
  -H 'Authorization: Bearer worker-key' -H 'Content-Type: application/json' \
  -d '{"commands":["RENDER"],"leaseSeconds":60}'
```

The example keeps its keys in the configuration in clear text, which is
enough to show the mechanism and not how to store a secret. A real provider
looks the key up where secrets are kept.

Check the same settings without starting anything by adding `--validate` to the
command. It prints them with the keys masked, or every error in them.

## A validator built in code

A factory only receives JSON. When the validator needs something the program
builds itself, such as a database handle, build the validator and hand it
over. It replaces the provider named in the configuration:

```go
err := server.Run(ctx,
	server.WithProducerValidator(producers),
	server.WithWorkerValidator(workers),
)
```

`server.WithConfig(cfg)` serves a `*config.Config` the program built, instead
of loading one. Run validates it and overlays nothing on it: no configuration
variable of the environment and no default. `CODEQ_PPROF`, `CODEQ_PPROF_ADDR`,
`GOMAXPROCS` and `GOMEMLIMIT` are not part of the configuration and are still read.

## Coming from `pkg/app`

`pkg/app` was removed in v0.6.0. A program that called `app.NewApplication`
with `app.WithProducerValidator` or `app.WithWorkerValidator`, then
`app.SetupMappings`, and served the engine itself, now calls `server.Run` with
the option of the same name. `server.Run` owns the HTTP server and the
shutdown, and does not expose the application, its gin engine or its
services.
