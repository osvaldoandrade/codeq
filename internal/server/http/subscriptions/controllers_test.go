package subscriptions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0018: a subscription belongs to the tenant of the token that created
// it and covers only commands that token may claim.

const (
	testTenant   = "tenant-a"
	testCallback = "https://worker.example/hook"
)

// recordingService records what the handlers ask and answers with err.
type recordingService struct {
	err      error
	creates  []string
	renewals []string
}

func (s *recordingService) Create(_ context.Context, tenantID, callbackURL string, eventTypes []domain.Command, deliveryMode, groupID string, ttlSeconds, minIntervalSeconds int) (*domain.Subscription, error) {
	names := make([]string, len(eventTypes))
	for i, evt := range eventTypes {
		names[i] = string(evt)
	}
	s.creates = append(s.creates, tenantID+" "+callbackURL+" ["+strings.Join(names, ",")+"]")
	if s.err != nil {
		return nil, s.err
	}
	return &domain.Subscription{ID: "sub-1", TenantID: tenantID, ExpiresAt: time.Unix(1700000000, 0).UTC()}, nil
}

func (s *recordingService) Heartbeat(_ context.Context, tenantID, id string, ttlSeconds int) (*domain.Subscription, error) {
	s.renewals = append(s.renewals, tenantID+" "+id)
	if s.err != nil {
		return nil, s.err
	}
	return &domain.Subscription{ID: id, TenantID: tenantID, ExpiresAt: time.Unix(1700000000, 0).UTC()}, nil
}

// serve runs handle for a worker of testTenant whose token carries the given
// event types; a nil slice sends the request without worker claims.
func serve(t *testing.T, handle gin.HandlerFunc, body string, params gin.Params, tokenEventTypes []string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = params
	c.Set("tenantID", testTenant)
	if tokenEventTypes != nil {
		c.Set("workerClaims", &auth.Claims{Subject: "worker-1", EventTypes: tokenEventTypes})
	}
	handle(c)
	return rec
}

func createBody(t *testing.T, eventTypes ...string) string {
	t.Helper()
	body := map[string]any{"callbackUrl": testCallback, "tenantId": "tenant-b"}
	if eventTypes != nil {
		body["eventTypes"] = eventTypes
	}
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func errorOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	code, _ := body["error"].(string)
	if message, _ := body["message"].(string); message == "" {
		t.Errorf("body %s has no message", rec.Body.String())
	}
	return code
}

func TestCreateSubscribesTheTokensTenantToGrantedEventTypes(t *testing.T) {
	tests := []struct {
		name      string
		token     []string
		requested []string
		want      string // what the service is asked to store
	}{
		{"named grant, granted types", []string{"render", "export"}, []string{"export"}, "[export]"},
		{"named grant, no types: the grant's commands", []string{"render", "export"}, nil, "[render,export]"},
		{"wildcard, ordinary types", []string{"*"}, []string{"render", "billing"}, "[render,billing]"},
		{"wildcard, no types: the service default", []string{"*"}, nil, "[]"},
		{"reserved command named by the grant", []string{"cf-logs"}, []string{"cf-logs"}, "[cf-logs]"},
		{"wildcard next to a named reserved command", []string{"*", "cf-logs"}, []string{"cf-logs", "render"}, "[cf-logs,render]"},
	}
	for _, tt := range tests {
		svc := &recordingService{}
		rec := serve(t, NewCreateSubscriptionController(svc).Handle, createBody(t, tt.requested...), nil, tt.token)
		want := testTenant + " " + testCallback + " " + tt.want
		if rec.Code != http.StatusOK || len(svc.creates) != 1 || svc.creates[0] != want {
			t.Errorf("%s: status %d, service asked %q; want 200 and %q (body %s)", tt.name, rec.Code, svc.creates, want, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"subscriptionId":"sub-1"`) {
			t.Errorf("%s: body %s", tt.name, rec.Body.String())
		}
	}
}

func TestCreateRefusesEventTypesTheTokenMayNotClaim(t *testing.T) {
	tests := []struct {
		name      string
		token     []string
		requested []string
	}{
		{"a type the grant does not name", []string{"render"}, []string{"export"}},
		{"one granted and one not", []string{"render"}, []string{"render", "export"}},
		{"a reserved command under a wildcard", []string{"*"}, []string{"cf-logs"}},
		{"a reserved command in another case", []string{"*"}, []string{"CF-Logs"}},
		{"no types and a grant that names none", []string{""}, nil},
	}
	for _, tt := range tests {
		svc := &recordingService{}
		rec := serve(t, NewCreateSubscriptionController(svc).Handle, createBody(t, tt.requested...), nil, tt.token)
		if rec.Code != http.StatusForbidden || errorOf(t, rec) != domain.ErrEventTypeNotAllowed.Code || len(svc.creates) != 0 {
			t.Errorf("%s: status %d body %s, %d creates; want 403 %s and no create", tt.name, rec.Code, rec.Body.String(), len(svc.creates), domain.ErrEventTypeNotAllowed.Code)
		}
	}
}

func TestCreateRejectsBadRequests(t *testing.T) {
	svc := &recordingService{}
	handle := NewCreateSubscriptionController(svc).Handle
	if rec := serve(t, handle, `{"eventTypes":["render"]}`, nil, []string{"*"}); rec.Code != http.StatusBadRequest || errorOf(t, rec) != domain.ErrInvalidRequest.Code {
		t.Errorf("missing callbackUrl: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serve(t, handle, `not json`, nil, []string{"*"}); rec.Code != http.StatusBadRequest || errorOf(t, rec) != domain.ErrInvalidRequest.Code {
		t.Errorf("malformed body: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serve(t, handle, createBody(t, "render"), nil, nil); rec.Code != http.StatusUnauthorized || errorOf(t, rec) != domain.ErrUnauthorized.Code {
		t.Errorf("no worker claims: %d %s", rec.Code, rec.Body.String())
	}
	if len(svc.creates) != 0 {
		t.Fatalf("refused requests reached the service: %q", svc.creates)
	}
	svc.err = domain.ErrInvalidRequest.Withf("invalid 'callbackUrl'")
	if rec := serve(t, handle, createBody(t, "render"), nil, []string{"*"}); rec.Code != http.StatusBadRequest || rec.Body.String() != `{"error":"invalid_request","message":"invalid 'callbackUrl'"}` {
		t.Errorf("service refusal: %d %s", rec.Code, rec.Body.String())
	}
	// A failure of the storage is no fault of the client.
	svc.err = errors.New("storage unavailable")
	if rec := serve(t, handle, createBody(t, "render"), nil, []string{"*"}); rec.Code != http.StatusInternalServerError || errorOf(t, rec) != domain.ErrInternal.Code {
		t.Errorf("storage failure: %d %s", rec.Code, rec.Body.String())
	}
}

func TestHeartbeatRenewsForTheTokensTenant(t *testing.T) {
	params := gin.Params{{Key: "id", Value: "sub-9"}}
	svc := &recordingService{}
	rec := serve(t, NewHeartbeatSubscriptionController(svc).Handle, `{"ttlSeconds":120,"tenantId":"tenant-b"}`, params, []string{"*"})
	if rec.Code != http.StatusOK || len(svc.renewals) != 1 || svc.renewals[0] != testTenant+" sub-9" {
		t.Fatalf("status %d, service asked %q; want 200 and the token's tenant", rec.Code, svc.renewals)
	}
	if !strings.Contains(rec.Body.String(), `"subscriptionId":"sub-9"`) || !strings.Contains(rec.Body.String(), `"expiresAt"`) {
		t.Fatalf("body %s", rec.Body.String())
	}
	// An empty body is accepted: the TTL is optional.
	if rec := serve(t, NewHeartbeatSubscriptionController(svc).Handle, ``, params, []string{"*"}); rec.Code != http.StatusOK {
		t.Fatalf("empty body: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serve(t, NewHeartbeatSubscriptionController(svc).Handle, `{"ttlSeconds":"long"}`, params, []string{"*"}); rec.Code != http.StatusBadRequest || errorOf(t, rec) != domain.ErrInvalidRequest.Code || len(svc.renewals) != 2 {
		t.Fatalf("malformed body: %d %s after %d renewals", rec.Code, rec.Body.String(), len(svc.renewals))
	}
}

// TestHeartbeatOfAnotherTenantsSubscriptionIsNotFound: the service reports a
// subscription of another tenant with the error of an unknown one, and the
// route answers 404 for both.
func TestHeartbeatOfAnotherTenantsSubscriptionIsNotFound(t *testing.T) {
	params := gin.Params{{Key: "id", Value: "sub-of-tenant-b"}}
	svc := &recordingService{err: domain.ErrNotFound.Withf("no such subscription")}
	rec := serve(t, NewHeartbeatSubscriptionController(svc).Handle, `{}`, params, []string{"*"})
	if rec.Code != http.StatusNotFound || rec.Body.String() != `{"error":"not_found","message":"no such subscription"}` {
		t.Fatalf("status %d body %s; want 404 not_found", rec.Code, rec.Body.String())
	}
	svc.err = errors.New("storage unavailable")
	if rec := serve(t, NewHeartbeatSubscriptionController(svc).Handle, `{}`, params, []string{"*"}); rec.Code != http.StatusInternalServerError {
		t.Fatalf("storage failure: %d %s", rec.Code, rec.Body.String())
	}
}

// TestOpenAPIHasTheFieldsOfTheTypes: the document of the HTTP API has the fields
// that these handlers read, also the ones that no test sends.
func TestOpenAPIHasTheFieldsOfTheTypes(t *testing.T) {
	openapi.API(t).CheckTypes(t, map[string]any{
		"CreateSubscription": createSubscriptionReq{},
		"RenewSubscription":  heartbeatSubReq{},
	})
}
