package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	members  = membersPath
	member   = members + "/n4"
	transfer = "/v1/codeq/admin/cluster/transfer"
	node     = nodePath
	welcome  = welcomePath
	step     = groupsPath + "/1"
	moved    = transferredPath

	newMember = `{"id":"n4","raftAddr":"host-4:7000","httpAddr":"http://host-4:8080"}`
	oneStep   = `{"action":"demote","clusterId":"c","id":"n4","after":7}`
	allMoved  = `{"clusterId":"c","groups":2}`
)

// asked is what the service was asked for.
type asked struct {
	member  membership.Member
	id, by  string
	within  time.Duration
	force   bool
	welcome membership.Welcome
	group   int
	step    membership.Step
	moved   membership.Transferred
}

type fakeService struct {
	got asked
	err error
	// noRecord is why the cluster cannot do anything yet.
	noRecord error
	// lost says that the cluster has lost its quorum, and restart which node
	// has to start again for a removal then.
	lost    bool
	restart string
	// overview is what Members answers, or nil for an empty one.
	overview *membership.Overview
}

func (s *fakeService) Available() error { return s.noRecord }

func (s *fakeService) outcome() (membership.Outcome, error) {
	return membership.Outcome{ID: "n4", Groups: 2, Changed: true}, s.err
}

func (s *fakeService) Members(context.Context) (membership.Overview, error) {
	if s.overview != nil {
		return *s.overview, s.err
	}
	return membership.Overview{Cluster: "c", Groups: []membership.GroupOverview{}}, s.err
}

func (s *fakeService) Add(_ context.Context, m membership.Member, by string, within time.Duration) (membership.Outcome, error) {
	s.got = asked{member: m, by: by, within: within}
	return s.outcome()
}

func (s *fakeService) Remove(_ context.Context, id, by string, force bool) (membership.Outcome, error) {
	s.got = asked{id: id, by: by, force: force}
	return s.outcome()
}

func (s *fakeService) RemoveLost(_ context.Context, id, by string) (membership.Outcome, bool, error) {
	if !s.lost {
		return membership.Outcome{}, false, nil
	}
	s.got = asked{id: id, by: by}
	outcome := membership.Outcome{ID: id, Groups: 2, Changed: true}
	if s.restart != "" {
		outcome.Recovery = &membership.Planned{Restart: s.restart, Lost: []string{id}, Stay: []string{s.restart}}
	}
	return outcome, s.err == nil, s.err
}

func (s *fakeService) Transfer(_ context.Context, to, by string) (membership.Outcome, error) {
	s.got = asked{id: to, by: by}
	return s.outcome()
}

func (s *fakeService) View(context.Context) (membership.Node, error) {
	return membership.Node{ID: "n4", Groups: []membership.Group{}}, s.err
}

func (s *fakeService) Welcome(_ context.Context, w membership.Welcome) (membership.Node, error) {
	s.got = asked{welcome: w}
	return membership.Node{ID: "n4", Groups: []membership.Group{}}, s.err
}

func (s *fakeService) Take(_ context.Context, group int, step membership.Step) (membership.Group, error) {
	s.got = asked{group: group, step: step}
	return membership.Group{Number: group, Leader: "n1", Servers: []membership.Server{}}, s.err
}

func (s *fakeService) Transferred(_ context.Context, t membership.Transferred) (membership.Outcome, error) {
	s.got = asked{moved: t}
	return s.outcome()
}

// routesOf returns the routes of a service, for the operator "ops". They are held to
// the OpenAPI document.
func routesOf(t *testing.T, service Service) *openapi.Checked {
	t.Helper()
	gin.SetMode(gin.TestMode)
	e := gin.New()
	routes := e.Group("/v1/codeq/admin/cluster", middleware.RequestIDMiddleware(), func(c *gin.Context) { c.Set("userClaims", &auth.Claims{Subject: "ops"}) })
	h := NewHandler(service)
	available, clustered := middleware.RequireAvailable(h.Available), middleware.RequireAvailable(h.Clustered)
	routes.GET("/members", available, h.Members)
	routes.POST("/members", available, h.Add)
	routes.DELETE("/members/:"+IDParam, h.RemoveLost, available, h.Remove)
	routes.POST("/transfer", available, h.Transfer)
	routes.GET("/node", clustered, h.View)
	routes.POST("/node/welcome", clustered, h.Welcome)
	routes.POST("/node/groups/:"+GroupParam, clustered, h.Take)
	routes.POST("/node/transferred", clustered, h.Transferred)
	return openapi.Check(t, e)
}

func send(to http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	to.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

// ask sends one request to the routes of a service.
func ask(t *testing.T, service Service, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return send(routesOf(t, service), method, path, body)
}

func TestTheRoutesOfACluster(t *testing.T) {
	t.Parallel()
	const outcome = `{"id":"n4","groups":2,"changed":true}`
	view := `{"id":"n4","groups":[]}`
	added := membership.Member{ID: "n4", RaftAddr: "host-4:7000", HTTPAddr: "http://host-4:8080"}
	for _, tc := range []struct {
		method, path, body string
		want               asked
		answer             string
	}{
		{http.MethodGet, members, "", asked{}, `{"clusterId":"c","groups":[]}`},
		{http.MethodPost, members, newMember, asked{member: added, by: "ops", within: 2 * time.Minute}, outcome},
		{http.MethodPost, members + "?timeoutSeconds=3600", newMember, asked{member: added, by: "ops", within: time.Hour}, outcome},
		{http.MethodDelete, member, "", asked{id: "n4", by: "ops"}, outcome},
		{http.MethodDelete, member + "?force=false", "", asked{id: "n4", by: "ops"}, outcome},
		{http.MethodDelete, member + "?force=true", "", asked{id: "n4", by: "ops", force: true}, outcome},
		{http.MethodPost, transfer, `{"to":"n2"}`, asked{id: "n2", by: "ops"}, outcome},
		{http.MethodPost, transfer, "", asked{by: "ops"}, outcome},
		{http.MethodGet, node, "", asked{}, view},
		{http.MethodPost, welcome, `{"clusterId":"c","began":0,"losses":[],"terms":[1,2],"entries":[3,4]}`, asked{welcome: membership.Welcome{Cluster: "c", Terms: []uint64{1, 2}, Entries: []uint64{3, 4}}}, view},
		{http.MethodPost, step, oneStep, asked{group: 1, step: membership.Step{Action: membership.Demote, Cluster: "c", ID: "n4", After: 7}}, `"leader":"n1"`},
		{http.MethodPost, moved, allMoved, asked{moved: membership.Transferred{Cluster: "c", Groups: 2}}, outcome},
	} {
		service := &fakeService{}
		rec := ask(t, service, tc.method, tc.path, tc.body)
		got, want := service.got, tc.want
		if len(got.welcome.Entries) != len(want.welcome.Entries) || got.welcome.Cluster != want.welcome.Cluster {
			t.Errorf("%s %s: welcomed with %+v", tc.method, tc.path, got.welcome)
		}
		got.welcome, want.welcome = membership.Welcome{}, membership.Welcome{}
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.answer) || got.member != want.member || got.id != want.id ||
			got.by != want.by || got.within != want.within || got.force != want.force || got.group != want.group || got.step != want.step || got.moved != want.moved {
			t.Errorf("%s %s %s: %d %s after %+v, want %s after %+v", tc.method, tc.path, tc.body, rec.Code, rec.Body, got, tc.answer, want)
		}
	}
}

func TestRequestsThatMakeNoSense(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		method, path, body string
		status             int
		answer             string
	}{
		{http.MethodPost, members, "", http.StatusBadRequest, "invalid body: EOF"},
		{http.MethodPost, members, `{"id":"n4","raftAddress":"host-4:7000"}`, http.StatusBadRequest, "raftAddress"},
		{http.MethodPost, members, newMember + newMember, http.StatusBadRequest, "only one JSON object is allowed"},
		{http.MethodPost, members + "?timeoutSeconds=0", newMember, http.StatusBadRequest, `"field":"timeoutSeconds"`},
		{http.MethodPost, members + "?timeoutSeconds=3601", newMember, http.StatusBadRequest, "must be a number from 1 to 3600"},
		{http.MethodPost, members + "?timeoutSeconds=2m", newMember, http.StatusBadRequest, "timeoutSeconds"},
		{http.MethodDelete, member + "?force", "", http.StatusBadRequest, `"field":"force"`},
		{http.MethodDelete, member + "?force=yes", "", http.StatusBadRequest, "must be true or false"},
		{http.MethodPost, transfer, `{"id":"n2"}`, http.StatusBadRequest, "unknown field"},
		{http.MethodPost, welcome, "[]", http.StatusBadRequest, "invalid body"},
		{http.MethodPost, step, "{", http.StatusBadRequest, "invalid body"},
		{http.MethodPost, moved, "", http.StatusBadRequest, "invalid body"},
		// A node of a later release means more by these than this one would do.
		{http.MethodPost, welcome, `{"clusterId":"c","began":0,"losses":[],"terms":[1,2],"entries":[3,4],"zone":"b"}`, http.StatusBadRequest, "unknown field"},
		{http.MethodPost, step, `{"action":"demote","clusterId":"c","id":"n4","after":7,"witness":true}`, http.StatusBadRequest, "unknown field"},
		{http.MethodPost, moved, `{"clusterId":"c","groups":2,"zone":"b"}`, http.StatusBadRequest, "unknown field"},
		{http.MethodPost, node + "/groups/first", oneStep, http.StatusNotFound, "there is no group"},
	} {
		service := &fakeService{}
		if rec := ask(t, service, tc.method, tc.path, tc.body); rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.answer) || service.got.by != "" {
			t.Errorf("%s %s %s: %d %s after %+v, want %d with %q", tc.method, tc.path, tc.body, rec.Code, rec.Body, service.got, tc.status, tc.answer)
		}
	}
}

func TestErrorsOfTheService(t *testing.T) {
	t.Parallel()
	for route, tc := range map[string]struct {
		body   string
		reason error
		status int
	}{
		"GET " + members:   {"", &membership.NoLeaderError{Group: 1}, http.StatusServiceUnavailable},
		"POST " + members:  {newMember, &membership.CatchingUpError{ID: "n4"}, http.StatusServiceUnavailable},
		"DELETE " + member: {"", &membership.QuorumError{ID: "n4"}, http.StatusConflict},
		"POST " + transfer: {"", &membership.TargetError{ID: "n4", Reason: "it does not vote"}, http.StatusConflict},
		"GET " + node:      {"", domain.ErrLeaderUnavailable, http.StatusServiceUnavailable},
		"POST " + welcome:  {"{}", &membership.MisdirectedStepError{Here: "theirs"}, http.StatusConflict},
		"POST " + step:     {oneStep, &membership.NotTakenError{Cause: errors.New("changed")}, http.StatusServiceUnavailable},
		"POST " + moved:    {allMoved, &membership.InvalidMemberError{Field: "groups"}, http.StatusBadRequest},
	} {
		method, path, _ := strings.Cut(route, " ")
		for err, want := range map[error]int{tc.reason: tc.status, errors.New("the store is closed"): http.StatusInternalServerError} {
			rec := ask(t, &fakeService{err: err}, method, path, tc.body)
			var answer domain.Error
			if json.Unmarshal(rec.Body.Bytes(), &answer) != nil || rec.Code != want || answer.Code != domain.AsError(err).Code {
				t.Errorf("%s: %d %s, want %d %s", route, rec.Code, rec.Body, want, domain.CodeOf(err))
			}
		}
		if rec := ask(t, nil, method, path, tc.body); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "without raft.enabled") {
			t.Errorf("%s without Raft: %d %s", route, rec.Code, rec.Body)
		}
	}
}

// A node can be asked about itself while the cluster has no ID. The members can
// be changed once it has one.
func TestTheRoutesBeforeTheClusterHasItsID(t *testing.T) {
	t.Parallel()
	for route, want := range map[string]int{
		"GET " + members: http.StatusServiceUnavailable, "POST " + members: http.StatusServiceUnavailable,
		"DELETE " + member: http.StatusServiceUnavailable, "POST " + transfer: http.StatusServiceUnavailable,
		"GET " + node: http.StatusOK, "POST " + welcome: http.StatusOK, "POST " + step: http.StatusOK, "POST " + moved: http.StatusOK,
	} {
		method, path, _ := strings.Cut(route, " ")
		service := &fakeService{noRecord: domain.ErrFeatureUnavailable}
		rec := ask(t, service, method, path, "{}")
		if refused := strings.Contains(rec.Body.String(), "feature_unavailable"); rec.Code != want || refused != (want != http.StatusOK) || refused && service.got.by != "" {
			t.Errorf("%s: %d %s", route, rec.Code, rec.Body)
		}
	}
}

// Without a quorum the node that is asked for a forced removal answers itself,
// also when the cluster has no ID yet. It answers no other request that way.
func TestAForcedRemovalWithoutAQuorum(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		service fakeService
		query   string
		status  int
		answer  string
	}{
		"it has to start again":         {fakeService{lost: true, restart: "n1"}, "?force=true", http.StatusAccepted, `"recovery":{"restart":"n1","lost":["n4"],"stay":["n1"]}`},
		"nothing is left to do":         {fakeService{lost: true}, "?force=true", http.StatusOK, `{"id":"n4","groups":2,"changed":true}`},
		"before the cluster has its ID": {fakeService{lost: true, restart: "n1", noRecord: domain.ErrFeatureUnavailable}, "?force=true", http.StatusAccepted, `"restart":"n1"`},
		"the member is not lost":        {fakeService{lost: true, err: &membership.NotLostError{ID: "n4", Reason: "it answers"}}, "?force=true", http.StatusConflict, `"error":"member_refused"`},
		"without force":                 {fakeService{lost: true, err: domain.ErrLeaderUnavailable}, "", http.StatusServiceUnavailable, `"error":"leader_unavailable"`},
		"nobody can tell":               {fakeService{lost: true}, "?force=1", http.StatusBadRequest, `"field":"force"`},
		"there is a leader":             {fakeService{noRecord: domain.ErrFeatureUnavailable}, "?force=true", http.StatusServiceUnavailable, `"error":"feature_unavailable"`},
	} {
		if rec := ask(t, &tc.service, http.MethodDelete, member+tc.query, ""); rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.answer) {
			t.Errorf("%s: %d %s, want %d with %s", name, rec.Code, rec.Body, tc.status, tc.answer)
		}
		if tc.service.restart != "" && (tc.service.got.id != "n4" || tc.service.got.by != "ops") {
			t.Errorf("%s: the service was asked for %+v", name, tc.service.got)
		}
	}
}

// elsewhere is the error of a node that does not lead.
type elsewhere struct{}

func (elsewhere) Error() string          { return "not the leader" }
func (elsewhere) LeaderHTTPAddr() string { return "http://n1" }
func (elsewhere) Unwrap() error {
	return domain.ErrLeaderUnavailable.Withf("this step is for the leader")
}

// What an operator asks for goes to the leader. What one node asks of another
// stays there: the error is for the one that asked. Without a gate the
// forwarder answers with its own text.
func TestOnlyRequestsOfAnOperatorAreForwarded(t *testing.T) {
	t.Parallel()
	for path, forwarded := range map[string]bool{members: true, node: false} {
		rec := ask(t, &fakeService{err: elsewhere{}}, http.MethodGet, path, "")
		if own := strings.Contains(rec.Body.String(), "this step is for the leader"); rec.Code != http.StatusServiceUnavailable || own == forwarded {
			t.Errorf("GET %s: %d %s", path, rec.Code, rec.Body)
		}
	}
}

func TestHowLongTheLeaderMayTake(t *testing.T) {
	t.Parallel()
	for query, want := range map[string]time.Duration{"": 2 * time.Minute, "?timeoutSeconds=5": 5 * time.Second, "?timeoutSeconds=-5": 0} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, members+query, http.NoBody)
		if got := AddTimeout(c); got != want {
			t.Errorf("%q: %v, want %v", query, got, want)
		}
		if got := ChangeTimeout(c); got != 30*time.Second {
			t.Errorf("a change may take %v", got)
		}
	}
}
