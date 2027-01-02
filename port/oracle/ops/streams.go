package ops

import (
	"context"
	"errors"
	"io"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/osvaldoandrade/codeq/internal/server/grpc/producer"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/worker"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// The tokens that the validator of a stream does not take. It takes every other one.
const (
	tokenRefused   = "refused"
	tokenUnchecked = "unchecked"
)

var streamOps = []Op{
	{
		Name: "grpc.producer", In: "claims events...", Out: "calls status message code text wait_ns answers...",
		From: "internal/server/grpc/producer.Server.Stream with the services of the server, with the store, the time and the IDs of http.request; an event is a ProducerEvent and an answer a ServerEvent, and the token that the first event has gives claims, unless it is refused or unchecked",
		Do: func(in Args) Answer {
			tokens, cfg := tokenOf{in.claims(0)}, newConfig()
			s := newStorage(cfg)
			defer s.close()
			app := newApplication(cfg, validators{tokens, tokens}, s)
			server := producer.New(app.Scheduler, app.ProducerValidator, app.Logger)
			server.Messages, server.Limits, server.RateLimits, server.Audit = app.Messages, declaredLimits(app.Config), app.RateLimits, app.Audit
			server.MaxMessageBytes = maxStreamMessageBytes(server.Limits)
			stream := newTalk[producerv1.ProducerEvent, producerv1.ServerEvent](in, 1)
			ended := server.Stream(stream)
			s.left()
			return stream.answer(s.asked, in, ended)
		},
	},
	{
		Name: "grpc.worker", In: "claims events...", Out: "calls status message code text wait_ns answers...",
		From: "internal/server/grpc/worker.Server.Stream, like grpc.producer with a WorkerEvent; both validators give the claims, and a Ready that names no lease has one of 60 seconds",
		Do: func(in Args) Answer {
			tokens, cfg := tokenOf{in.claims(0)}, newConfig()
			s := newStorage(cfg)
			defer s.close()
			app := newApplication(cfg, validators{tokens, tokens}, s)
			server := worker.New(app.Scheduler, app.Results, app.WorkerValidator, app.Logger, app.Config.DefaultLeaseSeconds)
			server.ProducerValidator, server.Limits, server.RateLimits = app.ProducerValidator, declaredLimits(app.Config), app.RateLimits
			server.MaxMessageBytes, server.Sessions = maxStreamMessageBytes(server.Limits), worker.NewSessions()
			stream := newTalk[workerv1.WorkerEvent, workerv1.ServerEvent](in, 1)
			ended := server.Stream(stream)
			s.left()
			return stream.answer(s.asked, in, ended)
		},
	},
}

// tokenOf is a validator that finds the same claims in every token.
type tokenOf struct{ claims *auth.Claims }

// Validate returns the claims, unless the token is one that stands for a failure.
func (t tokenOf) Validate(token string) (*auth.Claims, error) {
	switch token {
	case tokenRefused:
		return nil, auth.ErrInvalidToken
	case tokenUnchecked:
		return nil, &auth.UnavailableError{RetryAfter: 1500 * time.Millisecond}
	default:
		return t.claims, nil
	}
}

// talk is the stream of a client that sends its events one after the other, each when
// it has the answer to the one before.
type talk[In, Out any] struct {
	grpc.ServerStream

	events   []*In
	answered chan struct{}
	answers  []*Out
	sent     int
}

func newTalk[In, Out any, M interface {
	*In
	proto.Message
}](in Args, from int,
) *talk[In, Out] {
	t := &talk[In, Out]{answered: make(chan struct{}, len(in))}
	for _, text := range in[from:] {
		var event In
		if err := proto.Unmarshal(text, M(&event)); err != nil {
			panic(badQuestion(err.Error()))
		}
		t.events = append(t.events, &event)
	}
	return t
}

// Context never ends.
func (*talk[In, Out]) Context() context.Context { return context.Background() }

// Recv returns the next event once the one before has its answer.
func (t *talk[In, Out]) Recv() (*In, error) {
	if t.sent > 0 {
		<-t.answered
	}
	if t.sent == len(t.events) {
		return nil, io.EOF
	}
	t.sent++
	return t.events[t.sent-1], nil
}

// Send is called by one goroutine at a time.
func (t *talk[In, Out]) Send(answer *Out) error {
	t.answers = append(t.answers, answer)
	t.answered <- struct{}{}
	return nil
}

func (t *talk[In, Out]) answer(service *asked, question Args, ended error) Answer {
	end, _ := status.FromError(ended)
	var (
		refusal interface {
			GetCode() string
			GetMessage() string
		}
		code, text string
		wait       time.Duration
	)
	for _, detail := range end.Details() {
		if info, isWait := detail.(*errdetails.RetryInfo); isWait {
			wait = info.GetRetryDelay().AsDuration()
		} else if found, isRefusal := detail.(interface {
			GetCode() string
			GetMessage() string
		}); isRefusal {
			refusal = found
		}
	}
	if refusal != nil {
		code, text = refusal.GetCode(), refusal.GetMessage()
	}
	// What a client gets comes first, so that its IDs do not depend on what nobody sees.
	names := newIDs(question)
	answers := make([]any, 0, len(t.answers))
	for _, answer := range t.answers {
		message, isMessage := any(answer).(proto.Message)
		if !isMessage {
			panic(errors.New("an answer that is no message"))
		}
		content, err := proto.MarshalOptions{Deterministic: true}.Marshal(message)
		if err != nil {
			panic(err)
		}
		answers = append(answers, names.plain(content))
	}
	out := make([]any, 0, 6+len(t.answers))
	out = append(out, names.plain(encoded(service.calls)), uint32(end.Code()), end.Message(), code, text, wait)
	return ok(append(out, answers...)...)
}
