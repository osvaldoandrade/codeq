package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	listTenant  = "tenant-a"
	listCommand = "SYNC"
)

type listCall struct {
	cmd      domain.Command
	tenant   string
	state    domain.QueueState
	metadata map[string]string
	limit    int
	cursor   string
}

func serveList(t *testing.T, query string, page *domain.TaskPage, err error) (*httptest.ResponseRecorder, []listCall) {
	t.Helper()
	var calls []listCall
	svc := &mockSchedulerService{listFunc: func(_ context.Context, cmd domain.Command, tenant string, state domain.QueueState, metadata map[string]string, limit int, cursor string) (*domain.TaskPage, error) {
		calls = append(calls, listCall{cmd, tenant, state, metadata, limit, cursor})
		return page, err
	}}
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/codeq/admin/queues/"+listCommand+"/tasks?"+query, nil)
	c.Params = gin.Params{{Key: keyCommand, Value: listCommand}}
	c.Set("tenantID", listTenant)
	NewListTasksController(svc).Handle(c)
	return rec, calls
}

func TestListTasksControllerPassesQueryAndTenant(t *testing.T) {
	page := &domain.TaskPage{Tasks: []*domain.Task{{ID: "t1", Command: listCommand, TenantID: listTenant}}, NextCursor: "next"}
	rec, calls := serveList(t, "state=inProgress&limit=25&cursor=abc", page, nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	want := listCall{listCommand, listTenant, domain.QueueStateInProgress, nil, 25, "abc"}
	if len(calls) != 1 || !reflect.DeepEqual(calls[0], want) {
		t.Fatalf("service calls %+v, want [%+v]", calls, want)
	}
	var got domain.TaskPage
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Tasks) != 1 || got.NextCursor != "next" {
		t.Fatalf("body %s (%v)", rec.Body.String(), err)
	}
}

func TestListTasksControllerRejectsBadInput(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		svcErr      error
		calls       int
	}{
		{"missing state", "", nil, 0},
		{"unknown state", "state=pending", nil, 0},
		{"non-numeric limit", "state=ready&limit=ten", nil, 0},
		{"limit out of range", "state=ready&limit=9999", domain.ErrInvalidListLimit, 1},
		{"foreign cursor", "state=ready&cursor=x", domain.ErrInvalidCursor, 1},
		{"metadata key with two values", "state=ready&metadata.owner=a&metadata.owner=b", nil, 0},
		{"value that does not decode", "state=ready&metadata.done=50%", nil, 0},
		{"key that does not decode", "state=ready&metadata.a%zz=1", nil, 0},
	} {
		rec, calls := serveList(t, tc.query, nil, tc.svcErr)
		expectCode(t, tc.name, rec, domain.ErrInvalidRequest)
		if len(calls) != tc.calls {
			t.Fatalf("%s: %d service calls; want %d", tc.name, len(calls), tc.calls)
		}
	}
	rec, _ := serveList(t, "state=ready", nil, errors.New("disk"))
	expectError(t, "storage error", rec, domain.ErrInternal)
}

// TestListTasksControllerPassesTheMetadataFilter: every metadata.<key>
// parameter becomes one entry, decoded as any query parameter is, and the
// others stay what they are.
func TestListTasksControllerPassesTheMetadataFilter(t *testing.T) {
	for query, want := range map[string]map[string]string{
		"state=ready": nil,
		"state=ready&metadata=x&metadatas.owner=y":                         nil,
		"state=ready&metadata.owner=billing":                               {"owner": "billing"},
		"metadata.owner=billing&state=ready&metadata.kind=invoice&limit=5": {"owner": "billing", "kind": "invoice"},
		"state=ready&metadata.owner=billing&metadata.owner=billing":        {"owner": "billing"},
		"state=ready&metadata.owner=":                                      {"owner": ""},
		"state=ready&metadata.a.b%3Ac=x%20y%26z%3D%25":                     {"a.b:c": "x y&z=%"},
		"state=ready&metadata.a%2Bb=1%2B1":                                 {"a+b": "1+1"},
		"state=ready&metadata.metadata.owner=billing":                      {"metadata.owner": "billing"},
		// Without a filter, gin drops a parameter that does not decode.
		"state=ready&note=50%": nil,
	} {
		rec, calls := serveList(t, query, &domain.TaskPage{}, nil)
		if rec.Code != http.StatusOK || len(calls) != 1 || !reflect.DeepEqual(calls[0].metadata, want) {
			t.Errorf("%s: status %d, calls %+v; want the filter %v", query, rec.Code, calls, want)
		}
	}
}
