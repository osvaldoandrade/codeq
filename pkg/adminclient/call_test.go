package adminclient

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/apicodes"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	oneNode    = "http://one"
	threeNodes = "http://one,http://two,http://three"
)

// Every code of the API comes back as its error, with the name of the package before it.
func TestEveryCode(t *testing.T) {
	for code, want := range apicodes.Errors(t) {
		server := &nodes{replies: []reply{refusal(http.StatusConflict, code)}}
		synctest.Test(t, func(t *testing.T) {
			c := server.client(t, oneNode)
			err := c.DeleteTopic(within(t, time.Minute), "orders")
			var refused *domain.Error
			if !errors.Is(err, want) || !strings.HasPrefix(err.Error(), "adminclient: ") || !errors.As(err, &refused) || refused.Code != code || refused.RequestID != requestID {
				t.Errorf("%s comes back as %v, with %+v", code, err, refused)
			}
			for other, not := range apicodes.Errors(t) {
				// Of a request whose outcome is not known, the error says that too.
				if other != code && errors.Is(err, not) && !errors.Is(not, domain.ErrOutcomeUnknown) {
					t.Errorf("%v matches %s", err, other)
				}
			}
		})
	}
}

// What the client does with an answer that is not the one that was hoped for.
func TestWhatIsSentAgain(t *testing.T) {
	const minute = time.Minute
	var (
		nobody, broken = reply{err: errNobody}, reply{err: errBroken}
		failed         = refusal(http.StatusInternalServerError, "internal")
		interrupted    = refusal(http.StatusBadGateway, "leader_forward_interrupted")
		refused        = refusal(http.StatusConflict, "topic_in_use")
		limited        = reply{status: http.StatusTooManyRequests, body: `{"error":"rate_limited","message":"slow"}`, after: "7"}
	)
	get := func(ctx context.Context, c *Client) error { _, err := c.GetTopic(ctx, "orders"); return err }
	change := func(ctx context.Context, c *Client) error { return c.DeleteTopic(ctx, "orders") }
	once := func(ctx context.Context, c *Client) error { _, err := c.RunSchedule(ctx, "nightly"); return err }

	for what, tc := range map[string]struct {
		call      func(ctx context.Context, c *Client) error
		addresses string
		replies   []reply
		tries     int
		is        error // nil when the call succeeds
		unknown   bool  // whether the call says that nobody knows what became of it
	}{
		"nobody at the first address":                {change, threeNodes, []reply{nobody, done}, 2, nil, false},
		"nobody anywhere":                            {change, threeNodes, []reply{nobody}, 4, errNobody, false},
		"nobody at the only address":                 {change, oneNode, []reply{nobody}, 2, errNobody, false},
		"an old connection":                          {change, oneNode, []reply{broken, done}, 2, nil, false},
		"the connection breaks each time":            {change, oneNode, []reply{broken}, 2, errBroken, true},
		"it breaks, and then nobody is there":        {change, oneNode, []reply{broken, nobody}, 2, errNobody, true},
		"it breaks, and then the request is refused": {change, oneNode, []reply{broken, refused}, 2, domain.ErrTopicInUse, true},
		"a refusal":                                      {change, threeNodes, []reply{refused, done}, 1, domain.ErrTopicInUse, false},
		"a rate":                                         {change, threeNodes, []reply{limited, done}, 1, domain.ErrRateLimited, false},
		"no leader for a while":                          {change, threeNodes, []reply{noLeader, noLeader, noLeader, noLeader, noLeader, done}, 6, nil, false},
		"no leader, and then nobody":                     {change, oneNode, []reply{noLeader, noLeader, noLeader, nobody}, 5, errNobody, false},
		"nobody, and then no leader for a while":         {change, oneNode, []reply{nobody, noLeader, nobody, noLeader, nobody, done}, 6, nil, false},
		"the server fails once":                          {change, oneNode, []reply{failed, done}, 2, nil, false},
		"the server fails":                               {change, oneNode, []reply{failed}, 2, domain.ErrInternal, true},
		"the leader does not answer":                     {change, threeNodes, []reply{interrupted}, 4, domain.ErrLeaderForwardInterrupted, true},
		"a question whose connection breaks":             {get, oneNode, []reply{broken}, 2, errBroken, false},
		"a question that the server fails at":            {get, oneNode, []reply{failed}, 2, domain.ErrInternal, false},
		"a question that breaks off once":                {get, oneNode, []reply{broken, done}, 2, nil, false},
		"a run, and nobody at the first address":         {once, threeNodes, []reply{nobody, done}, 2, nil, false},
		"a run, and no leader for a while":               {once, oneNode, []reply{noLeader, noLeader, done}, 3, nil, false},
		"a run whose connection breaks":                  {once, threeNodes, []reply{broken, done}, 1, errBroken, true},
		"a run that the server fails at":                 {once, threeNodes, []reply{failed, done}, 1, domain.ErrInternal, true},
		"a run whose leader does not answer":             {once, threeNodes, []reply{interrupted, done}, 1, domain.ErrLeaderForwardInterrupted, true},
		"an answer that is not JSON":                     {once, oneNode, []reply{{status: http.StatusOK, body: "<html>"}}, 1, nil, true},
		"the answer of a proxy that has reached nobody":  {change, oneNode, []reply{{status: http.StatusBadGateway, body: "<html>"}}, 2, domain.ErrOutcomeUnknown, true},
		"the address of another server":                  {change, threeNodes, []reply{{status: http.StatusNotFound, body: "404 page not found"}}, 1, nil, false},
		"a token that the server cannot check for a bit": {change, oneNode, []reply{refusal(http.StatusServiceUnavailable, "auth_unavailable"), done}, 2, nil, false},
	} {
		t.Run(what, func(t *testing.T) {
			server := &nodes{replies: tc.replies}
			synctest.Test(t, func(t *testing.T) {
				c := server.client(t, tc.addresses)
				err := tc.call(within(t, minute), c)
				last := tc.replies[min(tc.tries, len(tc.replies))-1]
				if succeeded := last.body == done.body && last.err == nil; succeeded != (err == nil) || tc.is != nil && !errors.Is(err, tc.is) {
					t.Errorf("the call ends with %v, want %v", err, tc.is)
				}
				if errors.Is(err, domain.ErrOutcomeUnknown) != tc.unknown {
					t.Errorf("%v says that the outcome is unknown: %v, want %v", err, !tc.unknown, tc.unknown)
				}
			})
			if len(server.got) != tc.tries {
				t.Errorf("the request was sent %d times, want %d: %q", len(server.got), tc.tries, server.whom)
			}
			if tc.addresses == threeNodes {
				asked := slices.Compact(slices.Clone(server.whom))
				if len(asked) != len(server.whom) {
					t.Errorf("the addresses were not asked in turn: %q", server.whom)
				}
			}
		})
	}
}

// No call but these is sent once only, because they do something each time.
func TestWhatIsNotSentAgain(t *testing.T) {
	want := []string{"CleanupTasks", "PurgeQueue", "RequeueDeadLetters", "RunSchedule"}
	var got []string
	for name, r := range routes {
		if strings.HasPrefix(r.request, "GET ") {
			continue
		}
		server := &nodes{replies: []reply{{err: errBroken}}}
		synctest.Test(t, func(t *testing.T) {
			c := server.client(t, oneNode)
			_, err := r.call(within(t, time.Minute), c)
			if !errors.Is(err, errBroken) || errors.Is(err, domain.ErrOutcomeUnknown) != (name != "Backup") {
				t.Errorf("%s ends with %v", name, err)
			}
		})
		if len(server.got) == 1 {
			got = append(got, name)
		}
	}
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Errorf("sent once only: %q, want %q", got, want)
	}

	// The server can choose another node each time.
	server := &nodes{replies: []reply{{err: errBroken}}}
	synctest.Test(t, func(t *testing.T) {
		c := server.client(t, threeNodes)
		if _, err := c.TransferLeadership(t.Context(), ""); !errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Errorf("a transfer ends with %v", err)
		}
	})
	if want := []string{`POST /v1/codeq/admin/cluster/transfer {}`}; !slices.Equal(server.got, want) {
		t.Errorf("sent %q, want %q", server.got, want)
	}
}

// A call waits for a leader as long as its context allows.
func TestACallEndsWithItsContext(t *testing.T) {
	const patience = 20 * time.Second
	for what, tc := range map[string]struct {
		reply   reply
		unknown bool
		says    string
	}{
		"no node leads":              {noLeader, false, "leader_unavailable"},
		"the server does not answer": {reply{late: time.Hour}, true, ""},
	} {
		server := &nodes{replies: []reply{tc.reply}}
		synctest.Test(t, func(t *testing.T) {
			c := server.client(t, threeNodes)
			began := time.Now()
			err := c.DeleteTopic(within(t, patience), "orders")
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, domain.ErrOutcomeUnknown) != tc.unknown || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("%s: %v", what, err)
			}
			if took := time.Since(began); took != patience {
				t.Errorf("%s: it took %v, and the context has %v", what, took, patience)
			}
		})
		if n := len(server.got); n < 2 || n > 50 {
			t.Errorf("%s: %d requests in %v", what, n, patience)
		}
	}
}

// The server may work for a while on a request about many tasks, and on a change of the
// cluster.
func TestHowLongACallWaits(t *testing.T) {
	bulk, cluster := 60*time.Second, 90*time.Second
	patient := map[string]time.Duration{
		"PurgeQueue": bulk, "RequeueDeadLetters": bulk, "CleanupTasks": bulk, "ListQueues": bulk,
		"AddMember": cluster, "RemoveMember": cluster, "ForceRemoveMember": cluster, "TransferLeadership": cluster, "Backup": cluster,
	}
	for name, r := range routes {
		patience := cmp.Or(patient[name], 15*time.Second)
		for late, waits := range map[time.Duration]bool{patience - time.Second: true, patience + time.Second: false} {
			// Nobody is there for a second try.
			server := &nodes{replies: []reply{{status: http.StatusOK, body: r.answer, late: late}, {err: errNobody}}}
			synctest.Test(t, func(t *testing.T) {
				c := server.client(t, oneNode)
				began := time.Now()
				_, err := r.call(t.Context(), c)
				took := time.Since(began)
				gaveUp := errors.Is(err, errNobody) || err != nil && strings.Contains(err.Error(), "no answer in time")
				if waits && (gaveUp || took != late) || !waits && (!gaveUp || took < patience || took > patience+time.Second) {
					t.Errorf("%s: an answer after %v: %v after %v", name, late, err, took)
				}
			})
		}
	}
}

// A name that would lead to another route is not sent.
func TestNamesThatAreNone(t *testing.T) {
	server := &nodes{replies: []reply{done}}
	synctest.Test(t, func(t *testing.T) {
		c := server.client(t, oneNode)
		ctx := t.Context()
		for _, name := range []string{"", ".", ".."} {
			_, topic := c.GetTopic(ctx, name)
			_, subscription := c.GetSubscription(ctx, "orders", name)
			_, queue := c.PurgeQueue(ctx, name, domain.QueueStateReady, 0)
			_, member := c.RemoveMember(ctx, name)
			_, task := c.GetTask(ctx, name)
			for what, err := range map[string]error{
				"topic": topic, "subscription": subscription, "queue": queue, "member": member, "task": task, "schedule": c.DeleteSchedule(ctx, name),
				"callback": c.RedeliverCallback(ctx, name), "topic of a subscription": c.DeleteSubscription(ctx, name, "billing"),
			} {
				if !errors.Is(err, domain.ErrInvalidRequest) || !strings.HasPrefix(err.Error(), "adminclient: ") {
					t.Errorf("%q as the name of a %s: %v", name, what, err)
				}
			}
		}
		if _, err := c.PutSchedule(ctx, "nightly", ScheduleSpec{Payload: []byte("nothing")}); !errors.Is(err, domain.ErrInvalidRequest) {
			t.Errorf("a payload that is not JSON: %v", err)
		}
		if _, err := c.ForceRemoveMember(ctx, "a/b?c#d e"); err != nil {
			t.Error(err)
		}
	})
	if want := []string{"DELETE /v1/codeq/admin/cluster/members/a%2Fb%3Fc%23d%20e?force=true"}; !slices.Equal(server.got, want) {
		t.Errorf("sent %q, want %q", server.got, want)
	}
}

func TestAnOldServerCannotListItsQueues(t *testing.T) {
	server := &nodes{replies: []reply{{status: http.StatusOK, body: `{"codeq:q:mail:acme:pending:0":12}`}}}
	synctest.Test(t, func(t *testing.T) {
		c := server.client(t, oneNode)
		if _, err := c.ListQueues(t.Context(), QueueQuery{}); !errors.Is(err, domain.ErrFeatureUnavailable) {
			t.Errorf("got %v", err)
		}
	})
}

// A subscription is there until none of its tasks is left.
func TestAPurgeGoesOnUntilTheSubscriptionIsGone(t *testing.T) {
	inUse := refusal(http.StatusConflict, "subscription_in_use")
	inUse.late = 5 * time.Second
	purge := func(ctx context.Context, c *Client) error { return c.PurgeSubscription(ctx, "orders", "billing") }
	remove := func(ctx context.Context, c *Client) error { return c.DeleteSubscription(ctx, "orders", "billing") }
	for what, tc := range map[string]struct {
		call    func(ctx context.Context, c *Client) error
		replies []reply
		tries   int    // at least, when the context ends the call
		says    string // what the error says, if there is one
		ended   bool   // whether the context has ended
	}{
		"a large queue":          {purge, []reply{inUse, inUse, inUse, {status: http.StatusNoContent}}, 4, "", false},
		"a queue without an end": {purge, []reply{inUse}, 5, "subscription_in_use", true},
		"without a purge":        {remove, []reply{inUse}, 1, "subscription_in_use", false},
		"no permission":          {purge, []reply{refusal(http.StatusForbidden, "forbidden")}, 1, "forbidden", false},
	} {
		server := &nodes{replies: tc.replies}
		synctest.Test(t, func(t *testing.T) {
			c := server.client(t, oneNode)
			err := tc.call(within(t, 40*time.Second), c)
			if (err == nil) != (tc.says == "") || err != nil && !strings.Contains(err.Error(), tc.says) || errors.Is(err, context.DeadlineExceeded) != tc.ended {
				t.Errorf("%s: %v", what, err)
			}
		})
		if n := len(server.got); n < tc.tries || n > tc.tries && !tc.ended {
			t.Errorf("%s: %d requests, want %d", what, n, tc.tries)
		}
	}
}
