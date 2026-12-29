package producer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// failingCreator refuses every create with err.
type failingCreator struct{ err error }

func (f failingCreator) CreateTask(context.Context, domain.Command, string, int, string, int, string, string, string, time.Time, int, string) (*domain.Task, error) {
	return nil, f.err
}

// TestCreateAcksCarryTheCodeOfTheRESTAPI: the ack of a refused create has the
// code, the text and the wait that an HTTP create gets for the same failure.
func TestCreateAcksCarryTheCodeOfTheRESTAPI(t *testing.T) {
	var log strings.Builder
	logger := slog.New(slog.NewTextHandler(&log, nil))
	for _, tc := range []struct {
		err    error
		want   *domain.Error
		waits  time.Duration // the retry_after, 0 for none
		logged bool
	}{
		{domain.ErrTaskIDConflict, domain.ErrTaskIDConflict, 0, false},
		{fmt.Errorf("enqueue: %w", domain.ErrStorageCapacity), domain.ErrStorageCapacity, 30 * time.Second, false},
		{domain.ErrQueueFull.Withf("6 tasks wait"), domain.ErrQueueFull.Withf("6 tasks wait"), 5 * time.Second, false},
		{domain.ErrTaskExpired, domain.ErrTaskExpired, 0, false},
		{&webhookpolicy.DeniedError{Detail: "host x"}, domain.ErrInvalidRequest.Withf("destination not allowed: host x"), 0, false},
		{fmt.Errorf("commit: %w", domain.ErrLeaderUnavailable), domain.ErrLeaderUnavailable, time.Second, false},
		{fmt.Errorf("commit: %w", domain.ErrOutcomeUnknown), domain.ErrOutcomeUnknown, 0, true},
		{errors.New("pebble: disk on fire"), domain.ErrInternal, 0, true},
	} {
		refusal := &producerv1.Refusal{Code: tc.want.Code, Message: tc.want.Message}
		if tc.waits > 0 {
			refusal.RetryAfter = durationpb.New(tc.waits)
		}
		log.Reset()
		srv := New(oneByOne{failingCreator{tc.err}}, nil, logger)
		sess := &streamSession{tenantID: "tenant-a"}
		req := &producerv1.CreateTask{Seq: 7, Command: "render", Payload: []byte(`1`)}
		for _, ack := range append(srv.processBatch(context.Background(), sess, []*producerv1.CreateTask{req}), srv.processCreate(context.Background(), sess, req)) {
			if want := (&producerv1.CreateAck{Seq: 7, Refusal: refusal}); !proto.Equal(ack, want) {
				t.Errorf("%v: ack %v; want %v", tc.err, ack, want)
			}
		}
		if got := strings.Contains(log.String(), "codeq_request_failed"); got != tc.logged || strings.Contains(log.String(), tc.err.Error()) != tc.logged {
			t.Errorf("%v: log %q; want the failure logged = %v", tc.err, log.String(), tc.logged)
		}
	}
}

// TestCreatesTheStreamRefusesItself: what the stream validates before the
// scheduler sees the create.
func TestCreatesTheStreamRefusesItself(t *testing.T) {
	outOfRange := &timestamppb.Timestamp{Seconds: 1 << 60}
	for name, req := range map[string]*producerv1.CreateTask{
		"no create":            nil,
		"negative delay":       {Command: "render", DelaySeconds: -1},
		"NUL in the key":       {Command: "render", IdempotencyKey: "a\x00b"},
		"run_at out of range":  {Command: "render", RunAt: outOfRange},
		"expires_at too large": {Command: "render", ExpiresAt: outOfRange},
	} {
		creator := &recordingCreator{}
		ack := New(oneByOne{creator}, nil, nil).processCreate(context.Background(), &streamSession{}, req)
		if ack.Ok || ack.GetRefusal().GetCode() != domain.ErrInvalidRequest.Code || ack.GetRefusal().GetMessage() == "" {
			t.Errorf("%s: ack %+v, want invalid_request", name, ack)
		}
		if len(creator.created()) != 0 {
			t.Errorf("%s: the scheduler was asked to create it", name)
		}
	}
}

// TestServerErrorsCarryACode: a failure that belongs to no create.
func TestServerErrorsCarryACode(t *testing.T) {
	claims := &auth.Claims{Subject: "p", Raw: map[string]any{"tenantId": "local-tenant"}}
	hello := &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: "tok"}}}
	_, stream := runStream(t, claims, hello, &producerv1.ProducerEvent{})
	var got []*producerv1.ServerError
	for _, ev := range stream.sent {
		if e := ev.GetError(); e != nil {
			got = append(got, e)
		}
	}
	if len(got) != 2 {
		t.Fatalf("%d server errors, want one for the second Hello and one for the unknown event", len(got))
	}
	for i, want := range []*domain.Error{errAlreadyAuthenticated, errUnknownEvent} {
		if why := got[i].GetRefusal(); why.GetCode() != want.Code || why.GetMessage() != want.Message {
			t.Errorf("server error %d: %+v, want %v", i, got[i], want)
		}
	}
}

// TestTheServerKnowsEveryMessageOfAProducer: every kind of event that the package has,
// apart from a second Hello, gets an answer of its own.
func TestTheServerKnowsEveryMessageOfAProducer(t *testing.T) {
	stream := &fakeStream{ctx: context.Background()}
	sess := newStreamSession(stream.ctx, stream)
	defer sess.closeWriter()
	kinds := (&producerv1.ProducerEvent{}).ProtoReflect().Descriptor().Fields()
	for i := range kinds.Len() {
		ev := &producerv1.ProducerEvent{}
		event := ev.ProtoReflect()
		event.Set(kinds.Get(i), event.NewField(kinds.Get(i)))
		if answer := (&Server{}).take(stream.ctx, sess, ev); answer == nil && ev.GetHello() == nil {
			t.Errorf("the server does not know the event %s", kinds.Get(i).Name())
		}
	}
}
