package adminclient

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The server answers before the context ends, so that the error says what is missing.
func TestAddMemberWaitsForTheNode(t *testing.T) {
	member := Member{ID: "n-3", RaftAddr: "n-3:7000", HTTPAddr: "http://n-3:8080"}
	notReady := reply{status: http.StatusServiceUnavailable, body: `{"error":"member_not_ready","message":"n-3 lacks 12 entries of group 1"}`, after: "1"}
	added := reply{status: http.StatusOK, body: `{"id":"n-3","groups":4,"changed":true}`}
	slow := func(r reply, d time.Duration) reply { r.late = d; return r }

	for what, tc := range map[string]struct {
		context  time.Duration // 0 for one that does not end
		replies  []reply
		timeouts []string // of the requests
		err      string
	}{
		"it is ready at once":        {0, []reply{added}, []string{"30"}, ""},
		"it needs a while":           {0, []reply{slow(notReady, 30*time.Second), slow(notReady, 30*time.Second), added}, []string{"30", "30", "30"}, ""},
		"it never gets there":        {0, []reply{slow(notReady, 30*time.Second)}, []string{"30", "30", "30", "30"}, "n-3 lacks 12 entries"},
		"the caller has little time": {8500 * time.Millisecond, []reply{slow(notReady, 7*time.Second)}, []string{"7", "7"}, "n-3 lacks 12 entries"},
		"the caller has no time":     {500 * time.Millisecond, []reply{slow(notReady, time.Second)}, []string{"1"}, "deadline exceeded"},
		"the caller has much time":   {time.Hour, []reply{slow(notReady, 30*time.Second), added}, []string{"30", "30"}, ""},
		"it is refused":              {0, []reply{refusal(http.StatusConflict, "member_refused")}, []string{"30"}, "member_refused"},
	} {
		server := &nodes{replies: tc.replies}
		synctest.Test(t, func(t *testing.T) {
			c := server.client(t, oneNode)
			ctx := t.Context()
			if tc.context > 0 {
				ctx = within(t, tc.context)
			}
			began := time.Now()
			change, err := c.AddMember(ctx, member)
			if tc.err == "" && (err != nil || change.ID != "n-3" || change.Shards != 4 || !change.Changed) || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("%s: %+v, %v", what, change, err)
			}
			if took := time.Since(began); took > joinTime {
				t.Errorf("%s: it took %v", what, took)
			}
		})
		var timeouts []string
		for _, request := range server.requests() {
			target, _, _ := strings.Cut(strings.TrimPrefix(request, "POST "), " ")
			asked, err := url.Parse(target)
			if err != nil {
				t.Fatal(err)
			}
			timeouts = append(timeouts, asked.Query().Get("timeoutSeconds"))
		}
		if !slices.Equal(timeouts, tc.timeouts) {
			t.Errorf("%s: the server was given %q seconds, want %q", what, timeouts, tc.timeouts)
		}
	}
}

// Whoever has several addresses does not know which node is told to go on without the
// others.
func TestForceRemoveMemberGoesToOneNode(t *testing.T) {
	server := &nodes{replies: []reply{{status: http.StatusAccepted, body: `{"id":"n-2","groups":4,"changed":true,"recovery":{"restart":"n-0","lost":["n-2"],"stay":["n-0"]}}`}}}
	synctest.Test(t, func(t *testing.T) {
		c := server.client(t, threeNodes)
		if _, err := c.ForceRemoveMember(t.Context(), "n-2"); err == nil || !strings.Contains(err.Error(), "HTTPBaseURL") {
			t.Errorf("with three addresses: %v", err)
		}
	})
	if len(server.got) != 0 {
		t.Errorf("sent %q", server.got)
	}
	synctest.Test(t, func(t *testing.T) {
		c := server.client(t, oneNode)
		change, err := c.ForceRemoveMember(t.Context(), "n-2")
		if err != nil || change.Recovery == nil || change.Recovery.Restart != "n-0" {
			t.Errorf("with one address: %+v, %v", change, err)
		}
	})
}

// The reason of such a refusal ends by itself, so nobody has to repeat the call.
func TestAChangeWaitsForAMember(t *testing.T) {
	const wait = time.Minute
	notReady := reply{status: http.StatusServiceUnavailable, body: `{"error":"member_not_ready","message":"n-1 lacks 12 entries of group 1"}`, after: "5"}
	changed := reply{status: http.StatusOK, body: `{"id":"n-1","groups":4,"changed":true}`}
	for what, call := range map[string]func(context.Context, *Client) (*MemberChange, error){
		"a removal":          func(ctx context.Context, c *Client) (*MemberChange, error) { return c.RemoveMember(ctx, "n-1") },
		"a forced removal":   func(ctx context.Context, c *Client) (*MemberChange, error) { return c.ForceRemoveMember(ctx, "n-1") },
		"a transfer":         func(ctx context.Context, c *Client) (*MemberChange, error) { return c.TransferLeadership(ctx, "n-1") },
		"a transfer to some": func(ctx context.Context, c *Client) (*MemberChange, error) { return c.TransferLeadership(ctx, "") },
	} {
		for _, ready := range []bool{true, false} {
			server := &nodes{replies: []reply{notReady, notReady, notReady}}
			if ready {
				server.replies = append(server.replies, changed)
			}
			synctest.Test(t, func(t *testing.T) {
				c := server.client(t, oneNode)
				began := time.Now()
				change, err := call(within(t, wait), c)
				took := time.Since(began)
				if ready && (err != nil || change.ID != "n-1" || len(server.got) != 4 || took < 15*time.Second) {
					t.Errorf("%s: %+v, %v after %d requests and %v", what, change, err, len(server.got), took)
				}
				if !ready && (!errors.Is(err, context.DeadlineExceeded) || domain.CodeOf(err) != "member_not_ready" || took != wait) {
					t.Errorf("%s: %v after %v", what, err, took)
				}
			})
		}
	}
}

// The code is that of a later release of pkg/domain, or of this one.
func TestRemoveMemberIsRefused(t *testing.T) {
	server := &nodes{replies: []reply{refusal(http.StatusConflict, "quorum_at_risk")}}
	synctest.Test(t, func(t *testing.T) {
		c := server.client(t, threeNodes)
		_, err := c.RemoveMember(t.Context(), "n-2")
		if domain.CodeOf(err) != "quorum_at_risk" || errors.Is(err, context.DeadlineExceeded) || len(server.got) != 1 {
			t.Errorf("got %v after %d requests", err, len(server.got))
		}
	})
}
