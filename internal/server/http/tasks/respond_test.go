package tasks

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// testLimits are the batch limits of the default configuration.
var testLimits = limits.Limits{MaxCreateBatch: 100, MaxResultBatch: 100, MaxClaimBatch: 10}

// expectError holds an answer to exactly the status and the body of want: the
// code, its message and nothing else.
func expectError(t *testing.T, what string, rec *httptest.ResponseRecorder, want *domain.Error) {
	t.Helper()
	body, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != apierror.Status(want.Code) || rec.Body.String() != string(body) {
		t.Fatalf("%s: status %d body %s; want %d %s", what, rec.Code, rec.Body.String(), apierror.Status(want.Code), body)
	}
}

// expectCode holds an answer to a code, with whatever message it carries.
func expectCode(t *testing.T, what string, rec *httptest.ResponseRecorder, want *domain.Error) {
	t.Helper()
	var body domain.Error
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: body %s: %v", what, rec.Body.String(), err)
	}
	if rec.Code != apierror.Status(want.Code) || body.Code != want.Code || body.Message == "" {
		t.Fatalf("%s: status %d body %s; want %d %s with a message", what, rec.Code, rec.Body.String(), apierror.Status(want.Code), want.Code)
	}
}
