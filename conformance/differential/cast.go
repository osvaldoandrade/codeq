package differential

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	issuerName       = "https://issuer.differential.test"
	producerAudience = "codeq-producer"
	workerAudience   = "codeq-worker"
	// operatorTenant owns nothing. Its token takes the backups.
	operatorTenant = "differential-operator"
	operator       = "operator"
)

// Those who send the requests. Each run has tenants of its own, so what a run leaves
// behind is in nobody's way, and a sequence can run again on the same server.
const (
	admin    = "admin"    // may do everything in tenant a
	stranger = "stranger" // the same in tenant b
	producer = "producer" // of tenant a, without a scope
	reader   = "reader"   // may look at the queues of tenant a
	cleaner  = "cleaner"  // may handle the dead letters of tenant a
	worker   = "worker"   // may claim every command of tenant a
	second   = "second"   // another worker there, whose scopes decide
	narrow   = "narrow"   // a worker who may claim one command, and not give it back
	foreign  = "foreign"  // a worker of tenant b
	nobody   = "nobody"   // sends no token
	liar     = "liar"     // sends one that nobody has signed
	late     = "late"     // sends one that has ended
	idler    = "idler"    // a worker of nobody, see claimNothing
)

const (
	tenantA = "{{run}}-a"
	tenantB = "{{run}}-b"
)

// claims are what a token says, next to its issuer and its times.
type claims struct {
	audience, subject, tenant, scope, role string
	// eventTypes is left out when it is nil.
	eventTypes []string
	ended      bool
}

const everyWorkerScope = "codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result"

var cast = map[string]claims{
	admin:    {audience: producerAudience, subject: "ops@a.test", tenant: tenantA, role: "admin"},
	stranger: {audience: producerAudience, subject: "ops@b.test", tenant: tenantB, scope: "codeq:admin"},
	producer: {audience: producerAudience, subject: "app", tenant: tenantA},
	reader:   {audience: producerAudience, subject: "viewer", tenant: tenantA, scope: "codeq:queues:read"},
	cleaner:  {audience: producerAudience, subject: "cleaner", tenant: tenantA, scope: "codeq:dlq:manage codeq:schedules:manage"},
	worker:   {audience: workerAudience, subject: "worker-1", tenant: tenantA, scope: everyWorkerScope, eventTypes: []string{"*"}},
	second:   {audience: workerAudience, subject: "worker-2", tenant: tenantA, scope: everyWorkerScope},
	narrow:   {audience: workerAudience, subject: "worker-3", tenant: tenantA, scope: "codeq:claim codeq:result", eventTypes: []string{"Render"}},
	foreign:  {audience: workerAudience, subject: "worker-1", tenant: tenantB, scope: everyWorkerScope, eventTypes: []string{"*"}},
	late:     {audience: producerAudience, subject: "ops@a.test", tenant: tenantA, role: "admin", ended: true},
	idler:    {audience: workerAudience, subject: "idler", tenant: operatorTenant, scope: "codeq:claim", eventTypes: []string{"*"}},
	operator: {audience: producerAudience, subject: "operator", tenant: operatorTenant, scope: "codeq:operator"},
}

// issuer signs the tokens, and shows the key for them to the servers. Both servers get
// the same token.
type issuer struct {
	key    *rsa.PrivateKey
	server *httptest.Server
}

const keyID = "differential"

func newIssuer(tb testing.TB) *issuer {
	tb.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		tb.Fatal(err)
	}
	set, err := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kid": keyID, "kty": "RSA", "alg": "RS256", "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}}})
	if err != nil {
		tb.Fatal(err)
	}
	i := &issuer{key: key}
	i.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(contentType, "application/json")
		_, _ = w.Write(set)
	}))
	tb.Cleanup(i.server.Close)
	return i
}

// provider is the configuration of a server that takes the tokens for an audience.
func (i *issuer) provider(audience string) string {
	return fmt.Sprintf(`{"jwksUrl":%q,"issuer":%q,"audience":%q}`, i.server.URL, issuerName, audience)
}

// token returns the header Authorization of somebody in a run, and "" for nobody.
func (i *issuer) token(name, run string, now time.Time) (string, error) {
	switch name {
	case nobody:
		return "", nil
	case liar:
		return "Bearer not.a.token", nil
	}
	who, known := cast[name]
	if !known {
		return "", fmt.Errorf("nobody is called %q", name)
	}
	tenant := (&expansion{run: run}).expand(who.tenant)
	payload := jwt.MapClaims{
		"iss": issuerName, "aud": who.audience, "sub": who.subject, "tid": tenant,
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	}
	if who.ended {
		payload["iat"], payload["exp"] = now.Add(-2*time.Hour).Unix(), now.Add(-time.Hour).Unix()
	}
	if who.scope != "" {
		payload["scope"] = who.scope
	}
	if who.role != "" {
		payload["role"] = who.role
	}
	if who.eventTypes != nil {
		payload["eventTypes"] = who.eventTypes
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, payload)
	token.Header["kid"] = keyID
	signed, err := token.SignedString(i.key)
	if err != nil {
		return "", fmt.Errorf("sign a token: %w", err)
	}
	return "Bearer " + signed, nil
}
