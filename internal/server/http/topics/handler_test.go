package topics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type fakeService struct {
	topic   queuetopic.Topic
	page    queuetopic.Page
	asked   string // the last page that was asked for
	err     error
	created bool
	changed bool
}

const testPhysicalTopicID = "payments.events"

func (s *fakeService) Upsert(_ context.Context, tenantID, topicName string, policy queuetopic.Policy) (queuetopic.Topic, bool, bool, error) {
	s.topic = queuetopic.Topic{TopicID: queuetopic.PhysicalID(tenantID, topicName), TenantID: tenantID, TopicName: topicName, Policy: policy}
	return s.topic, s.created, s.changed, s.err
}

func (s *fakeService) Get(_ context.Context, tenantID, topicName string) (queuetopic.Topic, error) {
	if s.err != nil {
		return queuetopic.Topic{}, s.err
	}
	return queuetopic.Topic{TopicID: queuetopic.PhysicalID(tenantID, topicName), TenantID: tenantID, TopicName: topicName}, nil
}

func (s *fakeService) List(_ context.Context, tenantID string, limit int, cursor string) (queuetopic.Page, error) {
	s.asked = fmt.Sprintf("%d of %s behind %q", limit, tenantID, cursor)
	return s.page, s.err
}

func (s *fakeService) Delete(_ context.Context, tenantID, topicName string) error {
	s.topic = queuetopic.Topic{TenantID: tenantID, TopicName: topicName}
	return s.err
}

// codeOf returns the code of an error response, which always has a message.
func codeOf(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	var body domain.Error
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body.Message == "" {
		t.Fatalf("status %d body %s (%v); want a code and a message", response.Code, response.Body.String(), err)
	}
	return body.Code
}

func TestHandlerUpsert(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		service *fakeService
		status  int
		code    string
	}{
		{name: "create", body: validBody, service: &fakeService{created: true}, status: http.StatusCreated},
		{name: "update", body: validBody, service: &fakeService{changed: true}, status: http.StatusOK},
		{name: "malformed", body: `{`, service: &fakeService{}, status: http.StatusBadRequest, code: "invalid_request"},
		{name: "unknown field", body: `{"priorityTiers":[0],"maxAttempts":1,"deadLetterTopicRef":"events-dlq","extra":true}`, service: &fakeService{}, status: http.StatusBadRequest, code: "invalid_request"},
		{name: "multiple objects", body: validBody + `{}`, service: &fakeService{}, status: http.StatusBadRequest, code: "invalid_request"},
		{name: "too large", body: `{"deadLetterTopicRef":"` + strings.Repeat("x", maxRequestBytes) + `"}`, service: &fakeService{}, status: http.StatusRequestEntityTooLarge, code: "payload_too_large"},
		{name: "validation", body: validBody, service: &fakeService{err: &queuetopic.ValidationError{Field: "topicName", Message: "invalid"}}, status: http.StatusUnprocessableEntity, code: "validation_failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := request(t, tt.service, http.MethodPut, "/v1/codeq/admin/topics/events", tt.body)
			if response.Code != tt.status {
				t.Fatalf("status = %d, body=%s", response.Code, response.Body.String())
			}
			if tt.status < 300 && tt.service.topic.TopicID != testPhysicalTopicID {
				t.Fatalf("topic = %#v", tt.service.topic)
			}
			if tt.code != "" && codeOf(t, response) != tt.code {
				t.Fatalf("body = %s, want %s", response.Body.String(), tt.code)
			}
			if tt.code == "validation_failed" && !strings.Contains(response.Body.String(), `"field":"topicName"`) {
				t.Fatalf("body = %s, want it to name the field", response.Body.String())
			}
		})
	}
}

func TestHandlerGetErrorMapping(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{name: "success", status: http.StatusOK},
		{name: "not found", err: &queuetopic.NotFoundError{TopicID: testPhysicalTopicID}, status: http.StatusNotFound, code: "not_found"},
		{name: "conflict", err: &queuetopic.ConflictError{TopicID: testPhysicalTopicID}, status: http.StatusConflict, code: "topic_in_use"},
		{name: "unavailable", err: &queuetopic.UnavailableError{Reason: "raft"}, status: http.StatusServiceUnavailable, code: "feature_unavailable"},
		{name: "internal", err: errors.New("backend"), status: http.StatusInternalServerError, code: "internal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := request(t, &fakeService{err: tt.err}, http.MethodGet, "/v1/codeq/admin/topics/events", "")
			if response.Code != tt.status {
				t.Fatalf("status = %d, body=%s", response.Code, response.Body.String())
			}
			if tt.code != "" && codeOf(t, response) != tt.code {
				t.Fatalf("body = %s, want %s", response.Body.String(), tt.code)
			}
		})
	}
}

const listRoute = "/v1/codeq/admin/topics"

func TestHandlerListAnswersOnePage(t *testing.T) {
	topic := queuetopic.Topic{
		TopicID: testPhysicalTopicID, TenantID: "payments", TopicName: "events", Version: 3,
		Policy: queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 5},
	}
	service := &fakeService{page: queuetopic.Page{Topics: []queuetopic.Topic{topic}, NextCursor: "next"}}
	for query, asked := range map[string]string{
		"":                            `0 of payments behind ""`,
		"?limit=&cursor=":             `0 of payments behind ""`,
		"?limit=7":                    `7 of payments behind ""`,
		"?cursor=bGFzdA&limit=2":      `2 of payments behind "bGFzdA"`,
		"?cursor=last%2Bone":          `0 of payments behind "last+one"`,
		"?limit=0&cursor=bGFzdF9vbmU": `0 of payments behind "bGFzdF9vbmU"`,
	} {
		response := request(t, service, http.MethodGet, listRoute+query, "")
		if response.Code != http.StatusOK || service.asked != asked {
			t.Fatalf("%q: %d %s, asked for %s; want %s", query, response.Code, response.Body, service.asked, asked)
		}
		var page struct {
			Topics     []json.RawMessage `json:"topics"`
			NextCursor string            `json:"nextCursor"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || len(page.Topics) != 1 || page.NextCursor != "next" {
			t.Fatalf("%q: %s, %v", query, response.Body, err)
		}
		if want, _ := json.Marshal(topic); string(page.Topics[0]) != string(want) {
			t.Fatalf("%q: the topic %s, want it as GET of the topic answers it: %s", query, page.Topics[0], want)
		}
	}
	// The last page says so by having no cursor.
	service.page = queuetopic.Page{Topics: []queuetopic.Topic{}}
	if response := request(t, service, http.MethodGet, listRoute, ""); response.Body.String() != `{"topics":[]}` {
		t.Fatalf("an empty page: %s", response.Body)
	}
}

// The route is new, so no client can rely on a parameter that is ignored.
func TestHandlerListRefusesWhatItWouldMisread(t *testing.T) {
	for query, hint := range map[string]string{
		"limit=ten":         "invalid 'limit' (use 1 to 500)",
		"limit=5&limit=500": "'limit' is given more than once",
		"cursor=a&cursor=b": "'cursor' is given more than once",
		"cursor=%zz":        "percent-encode",
		"allTenants=true":   "unknown parameter 'allTenants' (use one of limit, cursor)",
		"tenant=acme":       "unknown parameter 'tenant'",
	} {
		service := &fakeService{}
		response := request(t, service, http.MethodGet, listRoute+"?"+query, "")
		if response.Code != http.StatusBadRequest || codeOf(t, response) != "invalid_request" || !strings.Contains(response.Body.String(), hint) {
			t.Errorf("%s: %d %s, want 400 with %q", query, response.Code, response.Body, hint)
		}
		if service.asked != "" {
			t.Errorf("%s: asked for %s", query, service.asked)
		}
	}
}

func TestHandlerListErrorMapping(t *testing.T) {
	for _, tt := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrInvalidCursor, http.StatusBadRequest, "invalid_request"},
		{domain.ErrInvalidListLimit, http.StatusBadRequest, "invalid_request"},
		{&queuetopic.UnavailableError{Reason: "raft"}, http.StatusServiceUnavailable, "feature_unavailable"},
		{errors.New("backend"), http.StatusInternalServerError, "internal"},
	} {
		if response := request(t, &fakeService{err: tt.err}, http.MethodGet, listRoute, ""); response.Code != tt.status || codeOf(t, response) != tt.code {
			t.Errorf("%v: %d %s, want %d %s", tt.err, response.Code, response.Body, tt.status, tt.code)
		}
	}
}

func TestHandlerDeleteRequiresExplicitPolicy(t *testing.T) {
	service := &fakeService{}
	response := request(t, service, http.MethodDelete, "/v1/codeq/admin/topics/events", "")
	if response.Code != http.StatusBadRequest || codeOf(t, response) != "invalid_request" {
		t.Fatalf("missing policy status = %d body = %s", response.Code, response.Body.String())
	}

	response = request(t, service, http.MethodDelete, "/v1/codeq/admin/topics/events?deletionPolicy=Delete", "")
	if response.Code != http.StatusNoContent || service.topic.TopicName != "events" {
		t.Fatalf("delete status = %d topic=%#v", response.Code, service.topic)
	}

	response = request(t, &fakeService{err: errors.New("backend")}, http.MethodDelete, "/v1/codeq/admin/topics/events?deletionPolicy=Delete", "")
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("delete error status = %d", response.Code)
	}
}

func TestHandlerFollowerWritesNeverRedirect(t *testing.T) {
	for name, url := range map[string]string{"known leader": "http://leader:8080/", "unknown leader": ""} {
		response := request(t, &fakeService{err: &leaderError{url: url}}, http.MethodPut, "/v1/codeq/admin/topics/events?trace=1", validBody)
		if response.Code != http.StatusServiceUnavailable || response.Header().Get("Location") != "" {
			t.Fatalf("%s: status = %d location=%q body=%s", name, response.Code, response.Header().Get("Location"), response.Body.String())
		}
		if response.Header().Get("Retry-After") != "1" || !strings.Contains(response.Body.String(), domain.ErrLeaderUnavailable.Code) {
			t.Fatalf("%s: not a retryable leader_unavailable: %v %s", name, response.Header(), response.Body.String())
		}
	}
}

func TestHandlerForwardsFollowerWritesToConfiguredLeader(t *testing.T) {
	type seen struct{ method, uri, body, forwarded, auth string }
	got := make(chan seen, 1)
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{r.Method, r.URL.RequestURI(), string(b), r.Header.Get(leaderforward.HeaderForwarded), r.Header.Get("Authorization")}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"topicId":"payments.events"}`))
	}))
	defer leader.Close()
	fwd := leaderforward.New(leaderforward.Config{
		Peers: func() map[string]string {
			return map[string]string{"node-1": "http://self.invalid:8080", "node-2": leader.URL}
		},
		SelfID: "node-1",
	})
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) { c.Set("tenantID", "payments"); c.Next() })
	handler := NewHandler(&fakeService{err: &leaderError{url: leader.URL}})
	engine.PUT("/v1/codeq/admin/topics/:topicName", fwd.Single(), handler.Upsert)
	req := httptest.NewRequest(http.MethodPut, "/v1/codeq/admin/topics/events?trace=1", strings.NewReader(validBody))
	req.Header.Set("Authorization", "Bearer topic-controller")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, req)
	if response.Code != http.StatusCreated || response.Body.String() != `{"topicId":"payments.events"}` {
		t.Fatalf("relayed status = %d body=%s", response.Code, response.Body.String())
	}
	s := <-got
	want := seen{http.MethodPut, "/v1/codeq/admin/topics/events?trace=1", validBody, "1", "Bearer topic-controller"}
	if s != want {
		t.Fatalf("leader saw %+v, want %+v", s, want)
	}
}

type leaderError struct{ url string }

func (e *leaderError) Error() string          { return "not leader" }
func (e *leaderError) LeaderHTTPAddr() string { return e.url }

const validBody = `{"priorityTiers":[0,3,5],"maxAttempts":5,"deadLetterTopicRef":"events-dlq","retentionSeconds":3600,"maxConsumers":20}`

func request(t *testing.T, service Service, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("tenantID", "payments")
		c.Next()
	})
	handler := NewHandler(service)
	engine.PUT("/v1/codeq/admin/topics/:topicName", handler.Upsert)
	engine.GET("/v1/codeq/admin/topics/:topicName", handler.Get)
	engine.GET(listRoute, handler.List)
	engine.DELETE("/v1/codeq/admin/topics/:topicName", handler.Delete)
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, req)
	return response
}
