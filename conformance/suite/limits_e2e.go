package suite

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
)

// The limits suite runs the server with small limits, so that every one of
// them is met exactly and passed by one.
var TestLimits = node.LimitSettings{
	MaxBodyBytes: 4096, MaxDelaySeconds: 3600, MaxLeaseSeconds: 120, MaxCreateBatch: 3, MaxResultBatch: 4, MaxClaimBatch: 2,
	MinScheduleIntervalSeconds: 60,
}

// OverflowSeconds is more nanoseconds than an int64 holds.
const OverflowSeconds = 10_000_000_000

// Sized returns the JSON of build(pad), with the pad that makes it exactly
// size bytes long.
func Sized(t *testing.T, size int64, build func(pad string) any) json.RawMessage {
	t.Helper()
	empty, err := json.Marshal(build(""))
	if err != nil {
		t.Fatal(err)
	}
	full, err := json.Marshal(build(strings.Repeat("x", int(size)-len(empty))))
	if err != nil || int64(len(full)) != size {
		t.Fatalf("body of %d bytes: got %d, %v", size, len(full), err)
	}
	return full
}

// ClaimAll claims n tasks of command and returns their IDs.
func (s *Suite) ClaimAll(command string, n int) []string {
	s.T.Helper()
	ids := make([]string, n)
	for i := range ids {
		r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", StaticWorker, map[string]any{"commands": []string{command}, "leaseSeconds": TestLimits.MaxLeaseSeconds})
		s.Expect(r, http.StatusOK, "", "claim at the lease limit")
		ids[i], _ = r.Body["id"].(string)
	}
	return ids
}
