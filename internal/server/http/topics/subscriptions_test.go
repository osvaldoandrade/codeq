package topics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	pathSubscriptions = "/v1/codeq/admin/topics/events/subscriptions"
	pathBilling       = pathSubscriptions + "/billing"
	deleteBilling     = pathBilling + "?deletionPolicy=Delete"
)

// fakeSubscriptions records the last call and answers with what the test sets.
type fakeSubscriptions struct {
	created bool
	err     error

	call   string
	policy queuetopic.Policy
	filter *queuetopic.Filter
}

func (s *fakeSubscriptions) answer(call string) (queuetopic.Subscription, error) {
	s.call = call
	return queuetopic.Subscription{TenantID: "payments", TopicName: "events", Name: "billing", Command: "events:billing"}, s.err
}

func (s *fakeSubscriptions) Upsert(_ context.Context, tenantID, topicName, name string, policy queuetopic.Policy, filter *queuetopic.Filter) (queuetopic.Subscription, bool, error) {
	s.policy, s.filter = policy, filter
	sub, err := s.answer("put " + tenantID + " " + topicName + " " + name)
	return sub, s.created, err
}

func (s *fakeSubscriptions) Get(_ context.Context, tenantID, topicName, name string) (queuetopic.Subscription, error) {
	return s.answer("get " + tenantID + " " + topicName + " " + name)
}

func (s *fakeSubscriptions) List(_ context.Context, tenantID, topicName string, limit int, cursor string) (queuetopic.SubscriptionPage, error) {
	sub, err := s.answer(fmt.Sprintf("list %s %s limit=%d cursor=%q", tenantID, topicName, limit, cursor))
	return queuetopic.SubscriptionPage{Subscriptions: []queuetopic.Subscription{sub}, NextCursor: "next"}, err
}

func (s *fakeSubscriptions) Delete(_ context.Context, tenantID, topicName, name, by string, purge bool) error {
	_, err := s.answer(fmt.Sprintf("delete %s %s %s by %q purge=%v", tenantID, topicName, name, by, purge))
	return err
}

// requestSubscription sends the request of an administrator. It returns the answer,
// and the target that the audit trail has for it.
func requestSubscription(t *testing.T, service SubscriptionService, method, target, body string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	entry := audit.Open(audit.Subject{}, true, time.Now)
	engine.Use(func(c *gin.Context) {
		c.Set("tenantID", "payments")
		c.Set("userRole", "ADMIN")
		c.Request = c.Request.WithContext(audit.NewContext(c.Request.Context(), entry))
		c.Next()
	})
	handler := NewSubscriptionHandler(service)
	routes := engine.Group("/v1/codeq/admin/topics/:topicName/subscriptions")
	routes.GET("", handler.List)
	routes.PUT("/:name", handler.Upsert)
	routes.GET("/:name", handler.Get)
	routes.DELETE("/:name", middleware.QueueScopeToPurge(), handler.Delete)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(method, target, strings.NewReader(body)))
	record, _ := entry.Close(audit.Answer{})
	return response, record.Target
}

func TestSubscriptionHandler(t *testing.T) {
	const filtered = `{"priorityTiers":[0],"maxAttempts":2,"deadLetterTopicRef":"events-dlq","maxDispatchPerSecond":5,"filter":{"metadata":{"region":"eu"}}}`
	for _, tc := range []struct {
		name, method, target, body string
		created                    bool
		err                        error
		status                     int
		code                       string // of the error
		call                       string // that the service gets
	}{
		{name: "create", method: http.MethodPut, target: pathBilling, body: filtered, created: true, status: http.StatusCreated, call: "put payments events billing"},
		{name: "update", method: http.MethodPut, target: pathBilling, body: filtered, status: http.StatusOK, call: "put payments events billing"},
		{name: "a policy alone", method: http.MethodPut, target: pathBilling, body: validBody, status: http.StatusOK, call: "put payments events billing"},
		{name: "malformed", method: http.MethodPut, target: pathBilling, body: `{`, status: http.StatusBadRequest, code: "invalid_request"},
		{name: "unknown field", method: http.MethodPut, target: pathBilling, body: `{"priorityTiers":[0],"filters":{}}`, status: http.StatusBadRequest, code: "invalid_request"},
		{name: "unknown field of the filter", method: http.MethodPut, target: pathBilling, body: `{"filter":{"payload":{}}}`, status: http.StatusBadRequest, code: "invalid_request"},
		{name: "two objects", method: http.MethodPut, target: pathBilling, body: validBody + `{}`, status: http.StatusBadRequest, code: "invalid_request"},
		{name: "refused", method: http.MethodPut, target: pathBilling, body: validBody, err: &queuetopic.ValidationError{Field: "filter.metadata", Message: "too long"}, status: http.StatusUnprocessableEntity, code: "validation_failed", call: "put payments events billing"},
		{name: "one too many", method: http.MethodPut, target: pathBilling, body: validBody, err: domain.ErrQuotaExceeded, status: http.StatusTooManyRequests, code: "quota_exceeded", call: "put payments events billing"},
		{name: "no topic", method: http.MethodPut, target: pathBilling, body: validBody, err: &queuetopic.NotFoundError{TopicID: testPhysicalTopicID}, status: http.StatusNotFound, code: "not_found", call: "put payments events billing"},

		{name: "read", method: http.MethodGet, target: pathBilling, status: http.StatusOK, call: "get payments events billing"},
		{name: "read a missing one", method: http.MethodGet, target: pathBilling, err: &queuetopic.SubscriptionNotFoundError{TopicID: testPhysicalTopicID, Name: "billing"}, status: http.StatusNotFound, code: "not_found", call: "get payments events billing"},
		{name: "list", method: http.MethodGet, target: pathSubscriptions, status: http.StatusOK, call: `list payments events limit=0 cursor=""`},
		{name: "list a page", method: http.MethodGet, target: pathSubscriptions + "?cursor=bGFzdA&limit=2", status: http.StatusOK, call: `list payments events limit=2 cursor="bGFzdA"`},
		{name: "list with a malformed limit", method: http.MethodGet, target: pathSubscriptions + "?limit=ten", status: http.StatusBadRequest, code: "invalid_request"},
		{name: "list with two limits", method: http.MethodGet, target: pathSubscriptions + "?limit=1&limit=2", status: http.StatusBadRequest, code: "invalid_request"},
		{name: "list with an unknown parameter", method: http.MethodGet, target: pathSubscriptions + "?name=billing", status: http.StatusBadRequest, code: "invalid_request"},
		{name: "list with the cursor of another list", method: http.MethodGet, target: pathSubscriptions + "?cursor=x", err: domain.ErrInvalidCursor, status: http.StatusBadRequest, code: "invalid_request", call: `list payments events limit=0 cursor="x"`},
		{name: "list fails", method: http.MethodGet, target: pathSubscriptions, err: errors.New("backend"), status: http.StatusInternalServerError, code: "internal", call: `list payments events limit=0 cursor=""`},

		{name: "delete", method: http.MethodDelete, target: deleteBilling, status: http.StatusNoContent, call: `delete payments events billing by "" purge=false`},
		{name: "delete with purge", method: http.MethodDelete, target: deleteBilling + "&purge=true", status: http.StatusNoContent, call: `delete payments events billing by "" purge=true`},
		{name: "delete without purge", method: http.MethodDelete, target: deleteBilling + "&purge=false", status: http.StatusNoContent, call: `delete payments events billing by "" purge=false`},
		{name: "an unclear purge", method: http.MethodDelete, target: deleteBilling + "&purge=yes", status: http.StatusBadRequest, code: "invalid_request"},
		{name: "an empty purge", method: http.MethodDelete, target: deleteBilling + "&purge=", status: http.StatusBadRequest, code: "invalid_request"},
		{name: "delete without its policy", method: http.MethodDelete, target: pathBilling, status: http.StatusBadRequest, code: "invalid_request"},
		{name: "delete with waiting tasks", method: http.MethodDelete, target: deleteBilling, err: &queuetopic.SubscriptionInUseError{TopicID: testPhysicalTopicID, Name: "billing"}, status: http.StatusConflict, code: "subscription_in_use", call: `delete payments events billing by "" purge=false`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &fakeSubscriptions{created: tc.created, err: tc.err}
			response, target := requestSubscription(t, service, tc.method, tc.target, tc.body)
			if response.Code != tc.status || service.call != tc.call {
				t.Fatalf("status %d and the call %q, body %s", response.Code, service.call, response.Body)
			}
			if tc.code != "" && codeOf(t, response) != tc.code {
				t.Fatalf("body = %s, want %s", response.Body, tc.code)
			}
			// A purge of the queue has the same target in the audit trail.
			if tc.method != http.MethodGet && tc.call != "" && target != "events:billing" {
				t.Errorf("the audit trail has the target %q", target)
			}
		})
	}

	service := &fakeSubscriptions{}
	_, _ = requestSubscription(t, service, http.MethodPut, pathBilling, filtered)
	want := queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 2, DeadLetterTopicRef: "events-dlq", Dispatch: queuetopic.Dispatch{MaxDispatchPerSecond: 5}}
	if !reflect.DeepEqual(service.policy, want) || service.filter == nil || service.filter.Metadata["region"] != "eu" {
		t.Errorf("the service got %+v and %+v", service.policy, service.filter)
	}
	var list struct {
		Subscriptions []queuetopic.Subscription `json:"subscriptions"`
		NextCursor    string                    `json:"nextCursor"`
	}
	response, _ := requestSubscription(t, service, http.MethodGet, pathSubscriptions, "")
	if err := json.Unmarshal(response.Body.Bytes(), &list); err != nil || len(list.Subscriptions) != 1 || list.Subscriptions[0].Command != "events:billing" || list.NextCursor != "next" {
		t.Errorf("list = %s, %v", response.Body, err)
	}
}
