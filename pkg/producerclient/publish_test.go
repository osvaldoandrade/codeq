package producerclient

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// What cannot reach the server as it is is refused before it is sent, like a create.
func TestAMessageThatIsNotSent(t *testing.T) {
	const broken = "secret\xff"
	onAPI(t, func(r *http.Request, body string) (int, string) {
		t.Errorf("the client sent %s", sent(r, body))
		return http.StatusOK, ""
	}, func(t *testing.T, c *Client) {
		t.Helper()
		for want, req := range map[string]PublishRequest{
			`"" is no name of a topic`:           {},
			`".." is no name of a topic`:         {Topic: ".."},
			`"a/b" is no name of a topic`:        {Topic: "a/b"},
			"the payload is not JSON":            {Payload: []byte(`{"a":`)},
			"the payload is null":                {Payload: []byte("null")},
			"the webhook is not UTF-8":           {Webhook: broken},
			"the message ID is not UTF-8":        {MessageID: broken},
			"the concurrency key is not UTF-8":   {ConcurrencyKey: broken},
			"the trace parent is not UTF-8":      {TraceParent: broken},
			"the trace state is not UTF-8":       {TraceState: broken},
			`the metadata "tenant" is not UTF-8`: {Metadata: map[string]string{"tenant": broken}},
		} {
			if !strings.Contains(want, "topic") {
				req.Topic = "orders"
			}
			got, err := c.Publish(t.Context(), req)
			if got != (Published{}) || !errors.Is(err, domain.ErrInvalidRequest) || err.Error() != "producerclient: invalid_request: "+want {
				t.Errorf("Publish returned %+v, %v, want %s", got, err, want)
			}
		}
	})
}

// A message goes out again under its ID until all of its tasks are stored.
func TestAMessageOverHTTP(t *testing.T) {
	type answer struct {
		status int
		body   string
	}
	const stored = `{"messageId":"order-1","tasks":[{"subscription":"billing","id":"order-1:billing"},{"subscription":"search","id":"order-1:search"}]}`
	answers := []answer{
		{http.StatusServiceUnavailable, `{"error":"publish_incomplete","message":"one of two","messageId":"order-1"}`},
		{http.StatusServiceUnavailable, `{"error":"leader_unavailable","message":"no leader","messageId":"order-1"}`},
		{http.StatusOK, `<html>`},
		{http.StatusOK, `{"ok":true}`},
		{http.StatusAccepted, stored},
	}
	var requests []string
	onAPI(t, func(r *http.Request, body string) (int, string) {
		requests = append(requests, r.URL.Host+" "+sent(r, body))
		next := answers[len(requests)-1]
		return next.status, next.body
	}, func(t *testing.T, c *Client) {
		t.Helper()
		got, err := c.Publish(t.Context(), PublishRequest{Topic: "orders", MessageID: "order-1", Payload: []byte(`{"html":"<b>"}`), Metadata: map[string]string{"region": "eu"}})
		if want := (Published{MessageID: "order-1", Tasks: 2}); got != want || err != nil {
			t.Errorf("Publish returned %+v, %v, want %+v", got, err, want)
		}
	})
	if len(requests) != len(answers) {
		t.Fatalf("the client sent %q", requests)
	}
	nodes := map[string]int{}
	for _, request := range requests {
		node, rest, _ := strings.Cut(request, " ")
		nodes[node]++
		if want := `POST /v1/codeq/topics/orders/publish {"payload":{"html":"<b>"},"messageId":"order-1","metadata":{"region":"eu"}}`; rest != want {
			t.Errorf("the client sent %s, want %s", rest, want)
		}
	}
	if len(nodes) != 2 {
		t.Errorf("the client has asked only %v", nodes)
	}
}

// An answer that is not that of this message leaves open what became of it.
func TestAMessageWithAStrangeAnswer(t *testing.T) {
	for body, text := range map[string]string{
		`<html>`:                               "the answer is not the JSON that was expected",
		`{"ok":true}`:                          `has answered the message m with ""`,
		`{"messageId":"another","tasks":[{}]}`: `has answered the message m with "another"`,
	} {
		onAPI(t, func(*http.Request, string) (int, string) { return http.StatusAccepted, body }, func(t *testing.T, c *Client) {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			got, err := c.Publish(ctx, PublishRequest{Topic: "orders", MessageID: "m"})
			if got != (Published{MessageID: "m"}) || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, domain.ErrOutcomeUnknown) || !strings.Contains(err.Error(), text) {
				t.Errorf("%s: Publish returned %+v, %v", body, got, err)
			}
		})
	}
}

// outcome is what a Publish in a goroutine of its own returns.
type outcome struct {
	Published
	err error
}

// publish calls Publish, and returns once the call has got as far as it can.
func (st *stage) publish(ctx context.Context, req PublishRequest) <-chan outcome {
	over := make(chan outcome, 1)
	req.Topic = "orders"
	go func() {
		got, err := st.Publish(ctx, req)
		over <- outcome{got, err}
	}()
	synctest.Wait()
	return over
}

// On a stream a message goes out again too: on the next one when there was no answer, and
// to another node when this one does not lead.
func TestAMessageOnAStream(t *testing.T) {
	onStage(t, 2, 2, func(st *stage) {
		over := st.publish(st.t.Context(), PublishRequest{Metadata: map[string]string{"region": "eu"}})
		s := st.open()
		first := s.message()
		if want := (&producerv1.Publish{Seq: first.Seq, Topic: "orders", Payload: []byte(`{}`), MessageId: first.MessageId, Metadata: map[string]string{"region": "eu"}}); !proto.Equal(first, want) || !domain.ValidTaskID(first.MessageId) {
			t.Errorf("the client sent %v, want %v", first, want)
		}
		again := func(s side) *producerv1.Publish {
			t.Helper()
			m := s.message()
			seq := m.Seq
			m.Seq = first.Seq
			if !proto.Equal(m, first) {
				t.Errorf("the client sent %v again as %v", first, m)
			}
			m.Seq = seq
			return m
		}
		s.End(codes.Unavailable)
		s = st.open()
		s.stored(again(s), 0, domain.ErrPublishIncomplete)
		s.stored(again(s), 0, domain.ErrInternal)
		s.stored(again(s), 0, domain.ErrLeaderUnavailable)
		other := st.open()
		if other.Node == s.Node {
			t.Error("the message went to the same node")
		}
		other.stored(again(other), 3, nil)
		if got := <-over; got.err != nil || got.Published != (Published{MessageID: first.MessageId, Tasks: 3}) {
			t.Errorf("Publish returned %+v", got)
		}

		// Messages share the stream, and each gets its own answer.
		calls := []<-chan outcome{st.publish(st.t.Context(), PublishRequest{MessageID: "a"}), st.publish(st.t.Context(), PublishRequest{MessageID: "b"})}
		messages := []*producerv1.Publish{other.message(), other.message()}
		other.stored(messages[1], 0, nil)
		other.stored(messages[0], 1, nil)
		for i, want := range []Published{{MessageID: "a", Tasks: 1}, {MessageID: "b"}} {
			if got := <-calls[i]; got.err != nil || got.Published != want {
				t.Errorf("Publish returned %+v, want %+v", got, want)
			}
		}
	})
}

// An error says whether some of the tasks may exist. Only then it comes with the ID of the
// message.
func TestWhetherAMessageMayExist(t *testing.T) {
	refuses := func(why *domain.Error) func(*stage) {
		return func(st *stage) {
			s := st.open()
			s.stored(s.message(), 0, why)
		}
	}
	for name, c := range map[string]struct {
		id     string // of the caller
		lost   bool   // a stream ends without the answer before that
		answer func(*stage)
		want   []error
		exists bool
	}{
		"refused":                               {answer: refuses(domain.ErrNotFound), want: []error{domain.ErrNotFound}},
		"refused under an ID of the caller":     {id: "mine", answer: refuses(domain.ErrTaskIDConflict), want: []error{domain.ErrTaskIDConflict}},
		"refused after a try without an answer": {lost: true, answer: refuses(domain.ErrQueueFull), want: []error{domain.ErrQueueFull}, exists: true},
		"refused after a try with an ID":        {id: "mine", lost: true, answer: refuses(domain.ErrQueueFull), want: []error{domain.ErrQueueFull}, exists: true},
		"incomplete in time": {answer: func(st *stage) {
			go func() {
				for s := range st.streams() {
					for event := range s.Got {
						s.refuse(event, domain.ErrPublishIncomplete)
					}
				}
			}()
		}, want: []error{domain.ErrPublishIncomplete, context.DeadlineExceeded}, exists: true},
		"no answer in time": {answer: func(st *stage) { st.open().message() }, want: []error{context.DeadlineExceeded}, exists: true},
		"nobody has asked":  {answer: func(st *stage) { st.Node(1).Stop() }, want: []error{context.DeadlineExceeded}},
	} {
		t.Run(name, func(t *testing.T) {
			onStage(t, 1, 1, func(st *stage) {
				ctx, cancel := context.WithTimeout(st.t.Context(), 10*time.Second)
				defer cancel()
				over := st.publish(ctx, PublishRequest{MessageID: c.id})
				chosen := c.id
				if c.lost {
					s := st.open()
					chosen = s.message().MessageId
					s.End(codes.Unavailable)
				}
				c.answer(st)
				got := <-over
				if slices.ContainsFunc(c.want, func(want error) bool { return !errors.Is(got.err, want) }) || errors.Is(got.err, domain.ErrOutcomeUnknown) != c.exists || !strings.HasPrefix(got.err.Error(), "producerclient: ") {
					t.Errorf("Publish returned the error %v", got.err)
				}
				if (got.MessageID != "") != c.exists || c.exists && chosen != "" && got.MessageID != chosen || got.Tasks != 0 {
					t.Errorf("Publish returned %+v, and the ID was %q", got.Published, chosen)
				}
			})
		})
	}
}
