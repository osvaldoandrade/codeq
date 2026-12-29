package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

type narrowValidator struct{}

func (narrowValidator) Validate(string) (*auth.Claims, error) {
	return &auth.Claims{Subject: "controller", Scopes: []string{"codeq:topics:manage"}, Raw: map[string]any{"tid": testTenantPayments, "tenant_epoch": "epoch"}}, nil
}

func TestTopicControllerTokenCannotUseTaskOrWorkerAPI(t *testing.T) {
	cfg := &config.Config{}
	for name, mw := range map[string]gin.HandlerFunc{"producer": AuthMiddleware(narrowValidator{}, cfg), "reader": AnyAuthMiddleware(nil, narrowValidator{}, cfg), "worker": WorkerAuthMiddleware(narrowValidator{}, narrowValidator{})} {
		t.Run(name, func(t *testing.T) {
			e := gin.New()
			e.POST("/v1/codeq/tasks", mw, func(c *gin.Context) { c.Status(204) })
			r := httptest.NewRequest(http.MethodPost, "/v1/codeq/tasks", nil)
			r.Header.Set("Authorization", "Bearer test-only")
			w := httptest.NewRecorder()
			e.ServeHTTP(w, r)
			if w.Code == 204 {
				t.Fatal("topic token reached task handler")
			}
		})
	}
}

type topicProofValidator struct{}

func (topicProofValidator) Validate(string) (*auth.Claims, error) {
	return &auth.Claims{Subject: "controller", Scopes: []string{auth.ScopeTopicsManage}, Raw: map[string]any{"tid": testTenantPayments, "tenant_epoch": strings.Repeat("a", 64)}}, nil
}

func TestTopicControllerChecksTenantLifetimeOnEveryUse(t *testing.T) {
	tenant, epoch, active := testTenantPayments, strings.Repeat("a", 64), true
	authority := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/internal/codeq/topic-authority" || r.Header.Get("Authorization") != "Bearer test-only" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"schemaVersion": "codeq-topic-authority/v1", "tenantId": tenant, "tenantEpoch": epoch, "active": active})
	}))
	defer authority.Close()
	old := topicAuthorityHTTP
	topicAuthorityHTTP = authority.Client()
	defer func() { topicAuthorityHTTP = old }()
	cfg := &config.Config{TopicControllerAuthorityURL: authority.URL + "/v1/internal/codeq/topic-authority"}
	e := gin.New()
	e.GET("/v1/codeq/admin/topics/:topicName", AuthMiddleware(topicProofValidator{}, cfg), RequireScope(auth.ScopeTopicsManage), func(c *gin.Context) { c.Status(204) })
	request := func() int {
		r := httptest.NewRequest(http.MethodGet, "/v1/codeq/admin/topics/jobs", nil)
		r.Header.Set("Authorization", "Bearer test-only")
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		return w.Code
	}
	if got := request(); got != 204 {
		t.Fatalf("valid proof: %d", got)
	}
	epoch = strings.Repeat("b", 64)
	if request() != 403 {
		t.Fatal("stale epoch accepted")
	}
	epoch = strings.Repeat("a", 64)
	tenant = "foreign"
	if request() != 403 {
		t.Fatal("cross tenant accepted")
	}
	tenant = testTenantPayments
	active = false
	if request() != 403 {
		t.Fatal("retired tenant accepted")
	}
	cfg.TopicControllerAuthorityURL = ""
	if request() != 403 {
		t.Fatal("disabled authority accepted")
	}
}

// TestAConfirmedTopicControllerReachesItsRoutesAndNoOther: the authority
// confirms the controller, and it still opens the topic routes, their list and the
// counters of a queue only (docs/platform-topic-authority.md). On these routes it
// deletes no tasks. The one route besides these repeats what the token says, and takes
// no word of the authority.
func TestAConfirmedTopicControllerReachesItsRoutesAndNoOther(t *testing.T) {
	const token = "controller"
	epoch := strings.Repeat("a", 64)
	asked := 0
	authority := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"schemaVersion": "codeq-topic-authority/v1", "tenantId": mwTenant, "tenantEpoch": epoch, "active": true})
	}))
	defer authority.Close()
	old := topicAuthorityHTTP
	topicAuthorityHTTP = authority.Client()
	defer func() { topicAuthorityHTTP = old }()

	its := map[string]bool{
		"PUT " + pathTopic: true, "GET " + pathTopic: true, "DELETE " + pathTopic: true,
		"PUT " + pathTopic + "/subscriptions/billing": true, "GET " + pathTopic + "/subscriptions/billing": true,
		"DELETE " + pathTopic + "/subscriptions/billing": true, "GET " + pathTopic + "/subscriptions": true,
		"GET " + pathAdminTopics: true, "GET " + pathAdminQueues + "/cflow-executar": true,
	}
	routes := append(slices.Clone(bindingRouteMatrix),
		routeCase{method: http.MethodGet, path: pathAdminQueues + "?allTenants=true"},
		routeCase{method: http.MethodDelete, path: pathTopic + "/subscriptions/billing?purge=true"})
	f := newBindingRouter(&config.Config{TopicControllerAuthorityURL: authority.URL + "/v1/internal/codeq/topic-authority"})
	f.producer[token] = &auth.Claims{Subject: token, Scopes: []string{auth.ScopeTopicsManage}, Raw: map[string]any{testClaimTID: mwTenant, "tenant_epoch": epoch}}
	reached := 0
	for _, rc := range routes {
		want := http.StatusForbidden
		if its[rc.method+" "+rc.path] {
			want = http.StatusOK
			reached++
		}
		if rc.path == routeWhoAmI {
			want = http.StatusOK
		}
		if code, body := f.do(t, rc.method, rc.path, token); code != want {
			t.Errorf("%s %s: %d %v, want %d", rc.method, rc.path, code, body, want)
		}
	}
	if reached != len(its) {
		t.Fatalf("%d of its %d routes were called", reached, len(its))
	}
	if confirmed := len(its) + 1; asked != confirmed { // one more for the purge, which is on one of its routes
		t.Errorf("the authority was asked %d times, want once for each of the %d requests it can confirm", asked, confirmed)
	}
}
