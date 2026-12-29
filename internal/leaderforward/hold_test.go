package leaderforward

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// joined is the answer of a create that found a task waiting: no commit.
func joined(c *gin.Context) {
	c.Header("X-From-The-Old-Store", "1")
	c.JSON(http.StatusAccepted, gin.H{"id": "task-of-the-old-store"})
}

// leading returns a group this node takes itself to lead. lost is what a
// majority says when it is asked.
func leading(lost error) (Leadership, *atomic.Int32) {
	asked := &atomic.Int32{}
	return fakeGroup{lost: lost, asked: asked}, asked
}

// A node whose leadership a majority confirms answers as before, and asks
// once.
func TestHeldAnswer_LeavesOnceTheLeadershipIsConfirmed(t *testing.T) {
	group, asked := leading(nil)
	f := newForwarder(t, "", []Leadership{group}, nil)
	rec := do(engine(f.Single(), joined), testRoute, `{}`, nil)
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), "task-of-the-old-store") {
		t.Fatalf("a confirmed leader answered %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-From-The-Old-Store") != "1" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("the headers of the answer are gone: %v", rec.Header())
	}
	if got := asked.Load(); got != 1 {
		t.Fatalf("the node asked %d times, want once", got)
	}
}

// The others have elected another leader. The answer this node had ready is
// dropped with its headers, and the request goes to the leader it names.
func TestHeldAnswer_GoesToTheNewLeaderInstead(t *testing.T) {
	leader := newLeader(t, accepted)
	group, asked := leading(hintErr(leader.URL))
	f := newForwarder(t, leader.URL, []Leadership{group}, nil)
	body := `{"command":"x","deduplicationKey":"k"}`
	rec := do(engine(f.Single(), joined), testRoute, body, nil)
	if rec.Code != http.StatusAccepted || rec.Body.String() != `{"id":"t-1"}` {
		t.Fatalf("the client got %d %s, want the answer of the leader", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-From-The-Old-Store") != "" {
		t.Fatalf("a header of the dropped answer reached the client: %v", rec.Header())
	}
	if seen := <-leader.seen; seen.body != body || seen.header.Get(HeaderForwarded) != "1" {
		t.Fatalf("the leader saw %q with %v", seen.body, seen.header)
	}
	if got := asked.Load(); got != 1 {
		t.Fatalf("the node asked %d times, want once", got)
	}
}

// A node that still takes itself for the leader knows no better one: the
// client is told to try again, and nothing of the old store reaches it.
func TestHeldAnswer_IsRefusedWhenNoLeaderIsKnown(t *testing.T) {
	for name, lost := range map[string]error{
		"no hint":     domain.ErrLeaderUnavailable,
		"empty hint":  hintErr(""),
		"own address": hintErr(selfURL),
	} {
		group, _ := leading(lost)
		f := newForwarder(t, "", []Leadership{group}, nil)
		rec := do(engine(f.Batch(), joined), testRoute, `{}`, nil)
		expectUnavailable(t, rec, name)
		if rec.Header().Get("X-From-The-Old-Store") != "" || strings.Contains(rec.Body.String(), "old-store") {
			t.Fatalf("%s: the dropped answer reached the client: %v %s", name, rec.Header(), rec.Body.String())
		}
	}
}

// A publish that this node worked on under an ID keeps the ID when its answer is
// dropped. The leader gets the message with it, so a part that is stored already is
// not stored again, and without a leader the publisher hears what to repeat.
func TestHeldAnswer_APublishKeepsTheIDOfItsMessage(t *testing.T) {
	leader := newLeader(t, accepted)
	for name, handler := range map[string]gin.HandlerFunc{
		"nobody confirms the answer":   joined,
		"the store says another leads": func(c *gin.Context) { WriteError(c, hintErr(leader.URL)) },
	} {
		publish := func(c *gin.Context) {
			NameMessage(c, "generated-here")
			handler(c)
		}
		group, _ := leading(hintErr(leader.URL))
		e := engine(newForwarder(t, leader.URL, []Leadership{group}, nil).Publish(), publish)
		for body, want := range map[string]string{
			`{"payload":1}`: `{"messageId":"generated-here","payload":1}`,
			// The publisher has named the message, and the handler worked under this ID.
			`{"payload":1,"messageId":"generated-here"}`: `{"payload":1,"messageId":"generated-here"}`,
		} {
			rec := do(e, testRoute, body, nil)
			if got := (<-leader.seen).body; rec.Code != http.StatusAccepted || rec.Body.String() != `{"id":"t-1"}` || got != want {
				t.Errorf("%s: %s was answered %d %s, and the leader got %s, want %s", name, body, rec.Code, rec.Body, got, want)
			}
		}
	}

	group, _ := leading(domain.ErrLeaderUnavailable)
	rec := do(engine(newForwarder(t, "", []Leadership{group}, nil).Publish(), func(c *gin.Context) {
		NameMessage(c, "generated-here")
		joined(c)
	}), testRoute, `{"payload":1}`, nil)
	if !strings.Contains(rec.Body.String(), `"messageId":"generated-here"`) || !strings.Contains(rec.Body.String(), domain.ErrLeaderUnavailable.Code) || rec.Code != http.StatusServiceUnavailable {
		t.Errorf("without a leader the publisher got %d %s, want 503 with the ID of the message", rec.Code, rec.Body)
	}
}

// It keeps the ID as well when this node leads again and the publish starts over here.
func TestAPublishStartsOverUnderTheSameID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ms = time.Millisecond
		f := (&cluster{}).forwarder(&history{time.Now(), []change{{0, selfURL}, {5 * ms, ""}, {100 * ms, selfURL}}})
		var got []string
		e := engine(f.Publish(), func(c *gin.Context) {
			body, _ := io.ReadAll(c.Request.Body)
			got = append(got, string(body))
			NameMessage(c, "generated-here")
			time.Sleep(10 * ms)
			c.Status(http.StatusAccepted)
		})
		f.ServeHere(e)
		rec := do(e, testRoute, `{"payload":1}`, nil)
		if want := []string{`{"payload":1}`, `{"messageId":"generated-here","payload":1}`}; rec.Code != http.StatusAccepted || !slices.Equal(got, want) {
			t.Errorf("%d %s, and the handler got %s, want %s", rec.Code, rec.Body, got, want)
		}
	})
}

// A handler that sends something long, a backup for example, sets a deadline
// for each piece through http.ResponseController. The controller reaches the
// connection through the held answer, and the answer is held all the same:
// its first byte waits for the confirmation, and without one nothing of it
// leaves.
func TestHeldAnswer_LetsAHandlerSetTheDeadlineOfItsWrites(t *testing.T) {
	for name, lost := range map[string]error{"confirmed": nil, "not confirmed": domain.ErrLeaderUnavailable} {
		t.Run(name, func(t *testing.T) {
			group, asked := leading(lost)
			f := newForwarder(t, "", []Leadership{group}, nil)
			set := make(chan error, 2)
			server := httptest.NewServer(engine(f.Single(), func(c *gin.Context) {
				sending := http.NewResponseController(c.Writer)
				set <- sending.SetWriteDeadline(time.Now().Add(time.Minute))
				c.Status(http.StatusOK)
				_, _ = c.Writer.WriteString("the first piece, ")
				set <- errors.Join(sending.Flush(), sending.SetWriteDeadline(time.Now().Add(time.Minute)))
				_, _ = c.Writer.WriteString("and the second")
			}))
			defer server.Close()

			resp, err := http.Post(server.URL+testRoute, "application/json", strings.NewReader(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := <-set; err != nil {
					t.Fatalf("the handler could not set the deadline of a write behind a held answer: %v", err)
				}
			}
			if lost == nil {
				if resp.StatusCode != http.StatusOK || string(body) != "the first piece, and the second" {
					t.Fatalf("a confirmed leader answered %d %q", resp.StatusCode, body)
				}
			} else if resp.StatusCode != http.StatusServiceUnavailable || string(body) != unavailable {
				t.Fatalf("a leader that nobody confirmed answered %d %q, want 503 and nothing of what the handler wrote", resp.StatusCode, body)
			}
			if got := asked.Load(); got != 1 {
				t.Fatalf("the node asked %d times, want once, at the first byte", got)
			}
		})
	}
}

// What cannot depend on the store is not held: a failure of the server, and
// the answer that tells the caller to come back later.
func TestHeldAnswer_PassesWhatSaysNothingAboutTheStore(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusGatewayTimeout, http.StatusTooManyRequests} {
		group, asked := leading(domain.ErrLeaderUnavailable)
		f := newForwarder(t, "", []Leadership{group}, nil)
		rec := do(engine(f.Single(), func(c *gin.Context) { c.String(status, "as it is") }), testRoute, `{}`, nil)
		if rec.Code != status || rec.Body.String() != "as it is" {
			t.Fatalf("an answer of %d came out as %d %s", status, rec.Code, rec.Body.String())
		}
		if got := asked.Load(); got != 0 {
			t.Fatalf("the node asked %d times for an answer of %d", got, status)
		}
	}
}

// Everything else is held, whatever its status and however it is written.
func TestHeldAnswer_HoldsEveryOtherAnswer(t *testing.T) {
	handlers := map[string]gin.HandlerFunc{
		"a refusal":            func(c *gin.Context) { apierror.Write(c, domain.ErrTaskNotFound) },
		"a conflict":           func(c *gin.Context) { apierror.Write(c, domain.ErrTaskAlreadyFinished) },
		"an invalid request":   func(c *gin.Context) { apierror.Write(c, domain.ErrInvalidRequest) },
		"a string":             func(c *gin.Context) { c.String(http.StatusOK, "from the old store") },
		"a status and no body": func(c *gin.Context) { c.Status(http.StatusNoContent) },
		"a status written now": func(c *gin.Context) { c.Status(http.StatusNoContent); c.Writer.WriteHeaderNow() },
		"nothing at all":       func(*gin.Context) {},
		"a flush before a body": func(c *gin.Context) {
			c.Status(http.StatusOK)
			c.Writer.Flush()
			_, _ = c.Writer.WriteString("from the old store")
		},
	}
	for name, handler := range handlers {
		group, asked := leading(domain.ErrLeaderUnavailable)
		f := newForwarder(t, "", []Leadership{group}, nil)
		rec := do(engine(f.Single(), handler), testRoute, `{}`, nil)
		expectUnavailable(t, rec, name)
		if got := asked.Load(); got != 1 {
			t.Fatalf("%s: the node asked %d times, want once", name, got)
		}
		confirmed, asked := leading(nil)
		f = newForwarder(t, "", []Leadership{confirmed}, nil)
		if rec := do(engine(f.Single(), handler), testRoute, `{}`, nil); rec.Code >= http.StatusInternalServerError {
			t.Fatalf("%s: a confirmed leader answered %d %s", name, rec.Code, rec.Body.String())
		}
		if got := asked.Load(); got != 1 {
			t.Fatalf("%s: a confirmed leader asked %d times, want once", name, got)
		}
	}
}

// A claim is not held, nor is a change of the members: see Claim and Longer.
func TestTheGatesThatDoNotHold(t *testing.T) {
	for name, gate := range map[string]func(*Forwarder) gin.HandlerFunc{
		"Claim":  (*Forwarder).Claim,
		"Read":   (*Forwarder).Read,
		"Longer": func(f *Forwarder) gin.HandlerFunc { return f.Longer(func(*gin.Context) time.Duration { return 0 }) },
	} {
		group, asked := leading(domain.ErrLeaderUnavailable)
		f := newForwarder(t, "", []Leadership{group}, nil)
		rec := do(engine(gate(f), func(c *gin.Context) { c.Status(http.StatusNoContent) }), testRoute, `{}`, nil)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%s: answered %d %s, want the answer of the handler", name, rec.Code, rec.Body.String())
		}
		if got := asked.Load(); got != 0 {
			t.Fatalf("%s: the node asked %d times", name, got)
		}
	}
}

// A handler that learns from the store that this node does not lead sends the
// request on. The answer of the leader is not one of this node, and passes.
func TestHeldAnswer_PassesTheAnswerOfTheLeader(t *testing.T) {
	leader := newLeader(t, accepted)
	group, asked := leading(domain.ErrLeaderUnavailable)
	f := newForwarder(t, leader.URL, []Leadership{group}, nil)
	rec := do(engine(f.Single(), func(c *gin.Context) { WriteError(c, hintErr(leader.URL)) }), testRoute, `{}`, nil)
	if rec.Code != http.StatusAccepted || rec.Body.String() != `{"id":"t-1"}` {
		t.Fatalf("the client got %d %s, want the answer of the leader", rec.Code, rec.Body.String())
	}
	if got := asked.Load(); got != 0 {
		t.Fatalf("the node asked %d times about an answer that is not its own", got)
	}
	if got := leader.calls.Load(); got != 1 {
		t.Fatalf("the leader was asked %d times, want once", got)
	}
}

// The handler of a batch answers item by item, and every item has a part of
// the request to itself. An item that was written, or whose outcome nobody
// knows, keeps its answer; one that was answered from the store without a
// commit is refused when the leadership is not confirmed.
func TestItem(t *testing.T) {
	unknown := domain.ErrOutcomeUnknown
	// The second and the last item are written: their store says so.
	outcomes := []error{unknown, nil, nil, domain.ErrTaskNotFound, domain.ErrInternal, domain.ErrRateLimited, nil}
	written := map[int]bool{1: true, 6: true}
	batch := func(got *[]error) gin.HandlerFunc {
		return func(c *gin.Context) {
			for i, outcome := range outcomes {
				ctx, confirmed := Item(c)
				if written[i] {
					leadership.From(ctx).Stored()
				}
				*got = append(*got, confirmed(outcome))
			}
			c.JSON(http.StatusOK, gin.H{"results": len(*got)})
		}
	}

	t.Run("lost", func(t *testing.T) {
		lost := hintErr("http://another-node")
		group, asked := leading(lost)
		f := newForwarder(t, "", []Leadership{group}, nil)
		var got []error
		rec := do(engine(f.Batch(), batch(&got)), testRoute, `{}`, nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"results":7`) {
			t.Fatalf("the answer of a batch that was checked item by item came out as %d %s", rec.Code, rec.Body.String())
		}
		want := []error{unknown, nil, lost, lost, domain.ErrInternal, domain.ErrRateLimited, nil}
		for i := range want {
			if !errors.Is(got[i], want[i]) || (want[i] == nil) != (got[i] == nil) {
				t.Errorf("item %d: %v, want %v", i, got[i], want[i])
			}
		}
		// The refusal of one item is not the answer of the next: each of
		// the two that were read from the store asked for itself.
		if got := asked.Load(); got != 2 {
			t.Fatalf("the node asked %d times, want once for each item that was answered from the store", got)
		}
	})
	t.Run("confirmed", func(t *testing.T) {
		group, asked := leading(nil)
		f := newForwarder(t, "", []Leadership{group}, nil)
		var got []error
		if rec := do(engine(f.Batch(), batch(&got)), testRoute, `{}`, nil); rec.Code != http.StatusOK {
			t.Fatalf("status %d", rec.Code)
		}
		for i := range outcomes {
			if !errors.Is(got[i], outcomes[i]) || (outcomes[i] == nil) != (got[i] == nil) {
				t.Errorf("item %d: %v, want %v", i, got[i], outcomes[i])
			}
		}
		if got := asked.Load(); got != 2 {
			t.Fatalf("the node asked %d times, want once for each item that was answered from the store", got)
		}
	})
	t.Run("without a held answer", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		e := gin.New()
		var got error
		e.POST(testRoute, func(c *gin.Context) {
			ctx, confirmed := Item(c)
			if leadership.From(ctx) != nil {
				t.Error("an item has a part of a request that does not exist")
			}
			got = confirmed(domain.ErrTaskNotFound)
			if ConfirmRefusal(c, nil) != nil || !errors.Is(ConfirmRefusal(c, domain.ErrTaskNotFound), domain.ErrTaskNotFound) {
				t.Error("a refusal changed on a node without Raft")
			}
			Stored(c)
		})
		do(e, testRoute, `{}`, nil)
		if !errors.Is(got, domain.ErrTaskNotFound) {
			t.Fatalf("on a node without Raft the item came out as %v", got)
		}
	})
}

// Items that one operation decides together tell by their outcome what was
// written. One without an error is stored and never asks; the refusals share
// what the request finds out.
func TestConfirmRefusal(t *testing.T) {
	lost := hintErr("http://another-node")
	group, asked := leading(lost)
	f := newForwarder(t, "", []Leadership{group}, nil)
	var got []error
	rec := do(engine(f.Batch(), func(c *gin.Context) {
		for _, outcome := range []error{nil, domain.ErrTaskNotFound, nil, domain.ErrTaskNotInProgress, domain.ErrOutcomeUnknown} {
			got = append(got, ConfirmRefusal(c, outcome))
		}
		c.JSON(http.StatusOK, gin.H{"results": len(got)})
	}), testRoute, `{}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	want := []error{nil, lost, nil, lost, domain.ErrOutcomeUnknown}
	for i := range want {
		if !errors.Is(got[i], want[i]) || (want[i] == nil) != (got[i] == nil) {
			t.Errorf("item %d: %v, want %v", i, got[i], want[i])
		}
	}
	if got := asked.Load(); got != 1 {
		t.Fatalf("the node asked %d times for the refusals of one request, want once", got)
	}
}

// An answer about what the request has written leaves without a
// confirmation.
func TestStored(t *testing.T) {
	group, asked := leading(domain.ErrLeaderUnavailable)
	f := newForwarder(t, "", []Leadership{group}, nil)
	rec := do(engine(f.Single(), func(c *gin.Context) {
		Stored(c)
		c.JSON(http.StatusOK, gin.H{"stored": true})
	}), testRoute, `{}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"stored":true`) {
		t.Fatalf("the answer about a stored result came out as %d %s", rec.Code, rec.Body.String())
	}
	if got := asked.Load(); got != 0 {
		t.Fatalf("the node asked %d times about an answer that says what it wrote", got)
	}
}

// The request of a held answer reaches the handlers, so that the leader
// gates of the stores can note the groups it was decided from.
func TestHeldAnswer_HandsTheRequestToTheHandlers(t *testing.T) {
	group, _ := leading(nil)
	f := newForwarder(t, "", []Leadership{group}, nil)
	var seen *leadership.Request
	do(engine(f.Single(), func(c *gin.Context) { seen = leadership.From(c.Request.Context()) }), testRoute, `{}`, nil)
	if seen == nil {
		t.Fatal("the handler of a held answer has no request to note its groups in")
	}
	do(engine(f.Claim(), func(c *gin.Context) { seen = leadership.From(c.Request.Context()) }), testRoute, `{}`, nil)
	if seen != nil {
		t.Fatal("a claim, which is not held, carries a request")
	}
}

// committed is the group of a leader with nothing to ask: every answer is
// confirmed already, as it is after a commit.
type committed struct{}

func (committed) RequireWriteLeader() error                                { return nil }
func (committed) RequireCurrentLeader(context.Context) error               { return nil }
func (committed) LeadershipMark() leadership.Mark                          { return leadership.Mark{Term: 1, Leads: true} }
func (committed) ConfirmLeadership(context.Context, leadership.Mark) error { return nil }

// BenchmarkHeldAnswer measures what the gate adds to a write that this node
// serves and that has committed: the request, the held answer and one look at
// what the group has confirmed.
func BenchmarkHeldAnswer(b *testing.B) {
	stored := func(c *gin.Context) {
		Stored(c)
		c.Data(http.StatusAccepted, "application/json", []byte(`{"id":"t-1"}`))
	}
	for name, gate := range map[string]func(*Forwarder) gin.HandlerFunc{
		"held":     (*Forwarder).Single,
		"not held": (*Forwarder).Read,
	} {
		b.Run(name, func(b *testing.B) {
			f := New(Config{SelfID: selfID, Groups: []Leadership{committed{}}})
			e := engine(gate(f), stored)
			b.ReportAllocs()
			for b.Loop() {
				req := httptest.NewRequest(http.MethodPost, testRoute, strings.NewReader(`{"command":"x"}`))
				e.ServeHTTP(httptest.NewRecorder(), req)
			}
		})
	}
}
