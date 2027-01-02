package suite

import (
	"strings"
	"time"
)

// ProducerToken mints a producer token of tenant without any role or scope.
func (s *Suite) ProducerToken(tenant string) string {
	now := time.Now().Unix()
	return s.Sign(map[string]any{
		claimIssuer: issuer, claimAudience: producerAud, claimSubject: "producer-of-" + tenant,
		claimTenant: tenant, claimIssuedAt: now - 5, claimExpiry: now + 295,
	})
}

// WorkerToken mints a worker token of tenant whose worker identity is
// subject. Two tenants may use the same subject: it is a label inside each.
func (s *Suite) WorkerToken(tenant, subject string, eventTypes ...string) string {
	if len(eventTypes) == 0 {
		eventTypes = []string{"*"}
	}
	now := time.Now().Unix()
	return s.Sign(map[string]any{
		claimIssuer: issuer, claimAudience: workerAud, claimSubject: subject,
		claimTenant: tenant, claimScope: "codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result", "eventTypes": eventTypes,
		claimIssuedAt: now - 5, claimExpiry: now + 295,
	})
}

// ExpectSameAsMissing asserts that got, the answer for an object of another
// tenant named id, equals missing, the answer of the same call for an object
// that does not exist. An answer may repeat the ID it was asked about, so
// each ID is replaced by a placeholder before the comparison.
func (s *Suite) ExpectSameAsMissing(got Answered, id string, missing Answered, missingID, label string) {
	s.T.Helper()
	a := strings.ReplaceAll(got.Raw, id, "<id>")
	b := strings.ReplaceAll(missing.Raw, missingID, "<id>")
	if got.Status != missing.Status || a != b {
		s.T.Fatalf("%s: %d %s; want the answer for a missing object: %d %s", label, got.Status, got.Raw, missing.Status, missing.Raw)
	}
}
