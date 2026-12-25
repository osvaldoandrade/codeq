package producer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// publish is the event of a message with a payload and nothing else.
func publish(seq uint64, topic string) *producerv1.ProducerEvent {
	return &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Publish{Publish: &producerv1.Publish{Seq: seq, Topic: topic, Payload: []byte(`1`)}}}
}

// messageRecorder remembers the messages it is asked to publish, and answers each
// with the same.
type messageRecorder struct {
	published     fanout.Published
	err           error
	messages      []fanout.Message
	runAt         time.Time
	delay         int
	parent, state string
}

func (r *messageRecorder) Publish(ctx context.Context, m fanout.Message, runAt time.Time, delaySeconds int) (fanout.Published, error) {
	r.messages, r.runAt, r.delay = append(r.messages, m), runAt, delaySeconds
	r.parent, r.state = tracing.TraceContextStrings(ctx)
	return r.published, r.err
}

// publishing is a server that publishes to the recorder, and a session of a tenant
// that may create every command that is not reserved.
func publishing(recorder *messageRecorder) (*Server, *streamSession) {
	srv := New(nil, nil, nil)
	srv.Messages = recorder
	return srv, &streamSession{tenantID: "tenant-a", grant: commandgrant.FromEventTypes([]string{"*"})}
}

// TestStreamPublishPassesTheMessageOn: with everything the producer says, for the
// tenant of the session. The ack counts the tasks.
func TestStreamPublishPassesTheMessageOn(t *testing.T) {
	spans.Discard(t)
	recorder := &messageRecorder{published: fanout.Published{MessageID: "order-1"}}
	recorder.published.Add("audit", "billing")
	srv, sess := publishing(recorder)
	runAt := time.Date(2030, 1, 2, 3, 4, 5, 6, time.UTC)
	ack := srv.publishAck(t.Context(), sess, &producerv1.Publish{
		Seq: 7, Topic: "orders", Payload: []byte(` {"n": 1} `), Priority: 3, Webhook: "https://example.com/done", MaxAttempts: 4, MaxDeferrals: 2,
		MessageId: "order-1", RunAt: timestamppb.New(runAt), DelaySeconds: 9, Metadata: map[string]string{"region": "eu"},
		TraceParent: spans.TraceParent, TraceState: spans.TraceState, ConcurrencyKey: "account-1", ConcurrencyLimit: 5,
	})
	if want := (&producerv1.PublishAck{Seq: 7, Ok: true, MessageId: "order-1", TaskCount: 2}); !proto.Equal(ack, want) {
		t.Errorf("ack %v, want %v", ack, want)
	}
	want := fanout.Message{
		ID: "order-1", TenantID: "tenant-a", Topic: "orders", Payload: ` {"n": 1} `, Priority: 3, Webhook: "https://example.com/done",
		Metadata: map[string]string{"region": "eu"}, MaxAttempts: 4, MaxDeferrals: 2, ConcurrencyKey: "account-1", ConcurrencyLimit: 5,
	}
	if got := recorder.messages[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("published %+v\nwant      %+v", got, want)
	}
	if !recorder.runAt.Equal(runAt) || recorder.delay != 9 || recorder.parent != spans.TraceParent || recorder.state != spans.TraceState {
		t.Errorf("for %v, in %d seconds, in the trace %q %q", recorder.runAt, recorder.delay, recorder.parent, recorder.state)
	}

	// A payload that is missing is null, as in a create on the stream.
	if ack := srv.publishAck(t.Context(), sess, &producerv1.Publish{Topic: "orders"}); !ack.Ok || recorder.messages[1].Payload != "null" || !recorder.runAt.IsZero() {
		t.Errorf("a publish with a topic alone: %+v, %+v", ack, recorder.messages[1])
	}
}

// TestPublishesTheStreamRefusesItself: they reach nobody, and their acks name no
// message.
func TestPublishesTheStreamRefusesItself(t *testing.T) {
	recorder := &messageRecorder{}
	srv, sess := publishing(recorder)
	srv.Limits = limits.Limits{MaxBodyBytes: 100}
	for name, tc := range map[string]struct {
		req  *producerv1.Publish
		want *domain.Error
	}{
		"payload over the limit": {&producerv1.Publish{Topic: "orders", Payload: []byte(strings.Repeat("1", 101))}, domain.ErrPayloadTooLarge},
		"negative delay":         {&producerv1.Publish{Topic: "orders", DelaySeconds: -1}, domain.ErrInvalidRequest},
		"run_at out of range":    {&producerv1.Publish{Topic: "orders", RunAt: &timestamppb.Timestamp{Seconds: 1 << 60}}, domain.ErrInvalidRequest},
		"reserved topic":         {&producerv1.Publish{Topic: "cf-mail"}, domain.ErrEventTypeNotAllowed},
	} {
		tc.req.Seq = 7
		if ack := srv.publishAck(t.Context(), sess, tc.req); ack.Ok || ack.Seq != 7 || ack.GetRefusal().GetCode() != tc.want.Code || ack.MessageId != "" {
			t.Errorf("%s: ack %+v, want the code %s", name, ack, tc.want.Code)
		}
	}
	sess.grant = commandgrant.FromEventTypes([]string{"cf-mail"})
	if ack := srv.publishAck(t.Context(), sess, &producerv1.Publish{Topic: "cf-mail", Payload: []byte(strings.Repeat("1", 100))}); !ack.Ok || len(recorder.messages) != 1 {
		t.Errorf("a reserved topic that the token names: %+v, %d messages", ack, len(recorder.messages))
	}
}

// TestStreamPublishesDrawOnTheRateOfTheTenant: one token each, from the bucket of
// the creates.
func TestStreamPublishesDrawOnTheRateOfTheTenant(t *testing.T) {
	limiter := ratelimit.NewInMemoryLimiter()
	t.Cleanup(func() { _ = limiter.Close() })
	recorder := &messageRecorder{}
	recorder.published.Add("audit", "billing", "search")
	srv, sess := publishing(recorder)
	srv.Scheduler = oneByOne{&recordingCreator{}}
	srv.RateLimits = ratelimit.NewAPI(limiter, ratelimit.Bucket{RequestsPerMinute: 1, BurstSize: 2}, ratelimit.Bucket{}, ratelimit.Bucket{})
	if ack := srv.processCreate(t.Context(), sess, &producerv1.CreateTask{Command: "render"}); !ack.Ok {
		t.Fatalf("create: %+v", ack)
	}
	for i, want := range []string{"", domain.ErrRateLimited.Code} {
		if ack := srv.publishAck(t.Context(), sess, &producerv1.Publish{Topic: "orders"}); ack.GetRefusal().GetCode() != want || ack.Ok != (want == "") {
			t.Errorf("publish %d: %+v, want the code %q", i, ack, want)
		}
	}
	if len(recorder.messages) != 1 {
		t.Errorf("%d messages, want one", len(recorder.messages))
	}
}

// TestFailedStreamPublishNamesItsMessage: without the ID in the ack nobody could
// repeat a message that the server named, and a part of it may be stored. Only a
// message of which nothing is stored can be sent again as it was, so only its ack
// says when. The log has the cause of a failure and the ID.
func TestFailedStreamPublishNamesItsMessage(t *testing.T) {
	disk := errors.New("disk on fire")
	for _, tc := range []struct {
		err    error
		want   *domain.Error
		waits  time.Duration // the retry_after, 0 for none
		logged bool
	}{
		{domain.ErrTaskIDConflict, domain.ErrTaskIDConflict, 0, false},
		{fmt.Errorf("commit: %w", domain.ErrLeaderUnavailable), domain.ErrLeaderUnavailable, time.Second, false},
		{fmt.Errorf("%w (%w)", domain.ErrPublishIncomplete, disk), domain.ErrPublishIncomplete, 0, true},
		{disk, domain.ErrInternal, 0, true},
	} {
		refusal := &producerv1.Refusal{Code: tc.want.Code, Message: tc.want.Message}
		if tc.waits > 0 {
			refusal.RetryAfter = durationpb.New(tc.waits)
		}
		var log strings.Builder
		srv, sess := publishing(&messageRecorder{published: fanout.Published{MessageID: "generated", Tasks: []fanout.Copy{{}}}, err: tc.err})
		srv.Logger = slog.New(slog.NewTextHandler(&log, nil))
		ack := srv.publishAck(t.Context(), sess, &producerv1.Publish{Seq: 7, Topic: "orders"})
		if want := (&producerv1.PublishAck{Seq: 7, MessageId: "generated", Refusal: refusal}); !proto.Equal(ack, want) {
			t.Errorf("%v: ack %v; want %v", tc.err, ack, want)
		}
		if logged := strings.Contains(log.String(), "disk on fire") && strings.Contains(log.String(), "messageId=generated"); logged != tc.logged {
			t.Errorf("%v: log %q; want the cause logged = %v", tc.err, log.String(), tc.logged)
		}
	}
}

// lost is a group that this node takes itself to lead, and no majority agrees.
type lost struct{}

func (lost) LeadershipMark() leadership.Mark { return leadership.Mark{Term: 1, Leads: true} }

func (lost) ConfirmLeadership(context.Context, leadership.Mark) error {
	return domain.ErrLeaderUnavailable
}

// TestUnconfirmedStreamPublishNamesItsMessage: the answer came from a store that may be
// old, so the producer publishes the message again, under the ID that it has here.
func TestUnconfirmedStreamPublishNamesItsMessage(t *testing.T) {
	recorder := &messageRecorder{published: fanout.Published{MessageID: "generated"}}
	recorder.published.Add("audit")
	srv, sess := publishing(recorder)
	srv.Groups = []leadership.Group{lost{}}
	for _, recorder.err = range []error{nil, domain.ErrTaskIDConflict} {
		ack := srv.publishAck(srv.begin(t.Context()), sess, &producerv1.Publish{Seq: 7, Topic: "orders"})
		if ack.Ok || ack.Seq != 7 || ack.MessageId != "generated" || ack.TaskCount != 0 || ack.GetRefusal().GetCode() != domain.ErrLeaderUnavailable.Code {
			t.Errorf("the ack in place of %v: %+v, want leader_unavailable for the message", recorder.err, ack)
		}
	}
	// This one tells the producer to come back, whoever leads.
	recorder.err = domain.ErrQueueFull
	if ack := srv.publishAck(srv.begin(t.Context()), sess, &producerv1.Publish{Topic: "orders"}); ack.GetRefusal().GetCode() != domain.ErrQueueFull.Code {
		t.Errorf("a full queue: %+v", ack)
	}
}
