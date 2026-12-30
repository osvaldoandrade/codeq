package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// providerName is the value of producerAuthProvider and workerAuthProvider
// that selects this provider.
const providerName = "apikey"

// apiKeyConfig is the provider's configuration: the value of
// producerAuthConfig or of workerAuthConfig. Each kind of caller has its own
// set of keys.
//
//	{"keys": {"<key>": {"subject": "billing", "tenant": "acme"}}}
type apiKeyConfig struct {
	Keys map[string]apiKeyOwner `json:"keys"`
}

// apiKeyOwner is who holds a key and what the key allows.
type apiKeyOwner struct {
	// Subject names the caller. A worker's subject owns the leases of the
	// tasks it claims.
	Subject string `json:"subject"`
	// Tenant is the tenant every request made with the key acts in: 2 to 63
	// lowercase letters, digits and hyphens, starting with a letter.
	Tenant string `json:"tenant"`
	// Scopes are what the key may do. A producer key needs none to create
	// and read tasks. For the admin routes it needs the scope of a group of
	// routes, such as "codeq:schedules:manage", or "codeq:admin" for all of
	// them. A worker key needs one per operation: "codeq:claim",
	// "codeq:heartbeat", "codeq:abandon", "codeq:nack", "codeq:result".
	// pkg/auth has a constant for each.
	Scopes []string `json:"scopes,omitempty"`
	// EventTypes are the commands a worker key may claim, and no other. "*"
	// is every command except the reserved ones that start with "cf-",
	// which have to be named.
	//
	// A key without "eventTypes" has no such list: Claims.EventTypes is nil,
	// and a key with a worker scope may claim every command that is not
	// reserved. A key with an empty list, "eventTypes": [], may claim none
	// and is refused. Validate hands the list on as it is, so that nil stays
	// nil and an empty list stays a list.
	EventTypes []string `json:"eventTypes,omitempty"`
}

// apiKeyValidator accepts the configured keys. It keeps their digests, not
// the keys.
type apiKeyValidator struct {
	owners map[[sha256.Size]byte]apiKeyOwner
}

// newAPIKeyValidator is the factory registered under providerName. The
// server calls it once per kind of caller, with that caller's configuration.
func newAPIKeyValidator(raw json.RawMessage) (auth.Validator, error) {
	var cfg apiKeyConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("apikey auth: invalid config: %w", err)
	}
	if len(cfg.Keys) == 0 {
		return nil, errors.New("apikey auth: no keys configured")
	}
	owners := make(map[[sha256.Size]byte]apiKeyOwner, len(cfg.Keys))
	for key, owner := range cfg.Keys {
		if key == "" || owner.Subject == "" || owner.Tenant == "" {
			return nil, errors.New("apikey auth: every key needs a value, a subject and a tenant")
		}
		owners[sha256.Sum256([]byte(key))] = owner
	}
	return &apiKeyValidator{owners: owners}, nil
}

// Validate receives the bearer token of a request, without the "Bearer "
// prefix, and returns what the server needs to know about the caller.
func (v *apiKeyValidator) Validate(token string) (*auth.Claims, error) {
	owner, known := v.owners[sha256.Sum256([]byte(token))]
	if !known {
		// ErrInvalidToken is a refusal: the server answers 401. A provider
		// that cannot decide (its key store is down) returns an
		// auth.UnavailableError instead and the server answers 503.
		return nil, auth.ErrInvalidToken
	}
	return &auth.Claims{
		Subject:    owner.Subject,
		Scopes:     owner.Scopes,
		EventTypes: owner.EventTypes,
		// The tenant is read from the "tid" claim.
		Raw: map[string]any{"tid": owner.Tenant},
	}, nil
}
