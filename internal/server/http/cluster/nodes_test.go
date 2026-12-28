package cluster

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// serve runs the routes of a service at the addresses the server has them at.
func serve(t *testing.T, service Service) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	e := gin.New()
	h := NewHandler(service)
	e.DELETE(membersPath+"/:"+IDParam, h.Remove)
	e.GET(nodePath, h.View)
	e.POST(welcomePath, h.Welcome)
	e.POST(groupsPath+"/:"+GroupParam, h.Take)
	e.POST(transferredPath, h.Transferred)
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return srv.URL
}

// What one node asks arrives at the service of the other one, and the answer
// comes back.
func TestNodesAskEachOther(t *testing.T) {
	t.Parallel()
	service := &fakeService{}
	addr := serve(t, service)
	nodes := Nodes{
		Call: leaderforward.New(leaderforward.Config{}).Call,
		Report: func(_ context.Context, addr string) (clusterversion.Report, error) {
			return clusterversion.Report{NodeID: "at " + addr}, nil
		},
	}
	ctx := t.Context()
	if report, err := nodes.Version(ctx, addr); err != nil || report.NodeID != "at "+addr {
		t.Errorf("version: %+v, %v", report, err)
	}
	if node, err := nodes.View(ctx, addr); err != nil || node.ID != "n4" {
		t.Errorf("view: %+v, %v", node, err)
	}
	if node, err := nodes.Welcome(ctx, addr, membership.Welcome{Cluster: "c", Terms: []uint64{1, 1}, Entries: []uint64{1, 2}}); err != nil || node.ID != "n4" ||
		service.got.welcome.Cluster != "c" || !slices.Equal(service.got.welcome.Entries, []uint64{1, 2}) {
		t.Errorf("welcome: %+v, %v after %+v", node, err, service.got)
	}
	step := membership.Step{Action: membership.Fence, Cluster: "c", ID: "n4", For: membership.Promote}
	if group, err := nodes.Take(ctx, addr, 3, step); err != nil || group.Number != 3 || group.Leader != "n1" || service.got.group != 3 || service.got.step != step {
		t.Errorf("take: %+v, %v after %+v", group, err, service.got)
	}
	for _, force := range []bool{true, false} {
		if outcome, err := nodes.Remove(ctx, addr, "n 4?", force); err != nil || !outcome.Changed || service.got.id != "n 4?" || service.got.force != force {
			t.Errorf("remove: %+v, %v after %+v", outcome, err, service.got)
		}
	}

	done := membership.Transferred{Cluster: "c", Groups: 2}
	if err := nodes.Transferred(ctx, addr, done); err != nil || service.got.moved != done {
		t.Errorf("transferred: %v after %+v", err, service.got)
	}

	service.err = &membership.NotTakenError{Group: 3, Cause: errors.New("configuration changed since 7")}
	if group, err := nodes.Take(ctx, addr, 3, step); domain.CodeOf(err) != domain.ErrLeaderUnavailable.Code || !strings.Contains(err.Error(), "configuration changed since 7") || group.Leader != "" {
		t.Errorf("a step that is not taken: %+v, %v", group, err)
	}
}

// The operator is told that two releases do not understand each other, and not
// that something is wrong with the request, which was in order.
func TestAnotherReleaseDoesNotUnderstand(t *testing.T) {
	t.Parallel()
	for _, refusal := range []error{domain.ErrInvalidRequest.Withf("unknown field \"witness\""), domain.ErrNotFound} {
		addr := serve(t, &fakeService{err: refusal})
		_, err := Nodes{Call: leaderforward.New(leaderforward.Config{}).Call}.View(t.Context(), addr)
		var other *OtherReleaseError
		if !errors.As(err, &other) || other.Addr != addr || domain.CodeOf(err) != domain.ErrFeatureUnavailable.Code ||
			!strings.Contains(err.Error(), refusal.Error()) || !strings.Contains(err.Error(), "finish the upgrade") {
			t.Errorf("%v: %v", refusal, err)
		}
	}
}

// Every question ends some time, also when the operation it belongs to has all
// the time in the world.
func TestEveryQuestionEnds(t *testing.T) {
	t.Parallel()
	var given time.Duration
	limited := func(ctx context.Context) {
		until, set := ctx.Deadline()
		if given = time.Until(until); !set {
			given = 0
		}
	}
	nodes := Nodes{
		Call: func(ctx context.Context, _, _, _ string, _, _ any) error { limited(ctx); return nil },
		Report: func(ctx context.Context, _ string) (clusterversion.Report, error) {
			limited(ctx)
			return clusterversion.Report{}, nil
		},
	}
	for name, tc := range map[string]struct {
		ask func() error
		max time.Duration
	}{
		"version": {func() error { _, err := nodes.Version(t.Context(), ""); return err }, 5 * time.Second},
		"view":    {func() error { _, err := nodes.View(t.Context(), ""); return err }, 5 * time.Second},
		"welcome": {func() error { _, err := nodes.Welcome(t.Context(), "", membership.Welcome{}); return err }, 5 * time.Second},
		"take":    {func() error { _, err := nodes.Take(t.Context(), "", 0, membership.Step{}); return err }, 15 * time.Second},
		"remove":  {func() error { _, err := nodes.Remove(t.Context(), "", "n4", false); return err }, 30 * time.Second},
		"moved":   {func() error { return nodes.Transferred(t.Context(), "", membership.Transferred{}) }, 5 * time.Second},
	} {
		if err := tc.ask(); err != nil || given <= tc.max-2*time.Second || given > tc.max {
			t.Errorf("%s may take %v, %v; want %v", name, given, err, tc.max)
		}
	}
}
