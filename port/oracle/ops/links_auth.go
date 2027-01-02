package ops

import (
	"crypto/rsa"
	"maps"
	"slices"
	_ "unsafe" // for go:linkname

	"github.com/golang-jwt/jwt/v5"

	"github.com/osvaldoandrade/codeq/pkg/auth"
	_ "github.com/osvaldoandrade/codeq/pkg/auth/jwks" // What the links name.
)

// The functions that read tokens and the keys of their issuer.

type verificationKey struct {
	key *rsa.PublicKey
	alg string
}

//go:linkname buildClaims github.com/osvaldoandrade/codeq/pkg/auth/jwks.buildClaims
func buildClaims(claims jwt.MapClaims) *auth.Claims

//go:linkname parseKeySet github.com/osvaldoandrade/codeq/pkg/auth/jwks.parseKeySet
func parseKeySet(body []byte) (map[string]verificationKey, string)

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
