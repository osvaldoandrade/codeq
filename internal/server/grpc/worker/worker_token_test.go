package worker

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The worker stream takes the tokens the worker routes take (ADR 0018 rule
// 6). internal/authclaims decides, and its tests hold every case; the ones
// here hold the stream to that decision and to the status it ends with.

const tokenOfTest = "tok"

// open sends Hello with a token that worker and producer resolve and then asks
// for tasks of one command. It returns the codes of the errors the server
// reported on the stream and how the stream ended.
func open(t *testing.T, worker, producer auth.Validator, promote bool, command string) ([]string, error) {
	t.Helper()
	srv := New(failingBackend{}, failingBackend{}, worker, nil, 60, "codeq-worker")
	srv.ProducerValidator, srv.AllowProducerAsWorker = producer, promote
	stream := &eventStream{ctx: context.Background(), events: []*workerpb.WorkerEvent{
		{Event: &workerpb.WorkerEvent_Hello{Hello: &workerpb.Hello{Token: tokenOfTest}}},
		{Event: &workerpb.WorkerEvent_Ready{Ready: &workerpb.Ready{Commands: []string{command}}}},
	}}
	err := srv.Stream(stream)
	var refusals []string
	for _, ev := range stream.sent {
		if e := ev.GetError(); e != nil {
			refusals = append(refusals, e.Code)
		}
	}
	return refusals, err
}

func producerClaims(scopes, eventTypes []string) *auth.Claims {
	return &auth.Claims{Subject: "api-key-1", Scopes: scopes, EventTypes: eventTypes, Raw: map[string]any{"tid": "acme"}}
}

func TestTheStreamTakesTheTokensTheWorkerRoutesTake(t *testing.T) {
	const render, export = "render", "export"
	workerScopes := []string{auth.ScopeClaim, auth.ScopeResult}
	controller := producerClaims(append(slices.Clone(workerScopes), auth.ScopeTopicsManage), []string{"*"})
	binding := producerClaims([]string{authclaims.PublishScope}, []string{render})
	refused := mapValidator{}
	for name, tc := range map[string]struct {
		claims  *auth.Claims
		promote bool
		command string
		// ends is the status of the stream; code is what a Ready got on a
		// stream that opened, "" for a claim that was made.
		ends codes.Code
		code string
	}{
		"worker scopes and a grant":                      {claims: producerClaims(workerScopes, []string{render}), command: render},
		"a command outside the grant":                    {claims: producerClaims(workerScopes, []string{render}), command: export, code: "event_type_not_allowed"},
		"a grant without the scope to claim":             {claims: producerClaims([]string{auth.ScopeNack}, []string{render}), command: render, code: "forbidden"},
		"no worker scope":                                {claims: producerClaims([]string{auth.ScopeAdmin}, []string{render}), command: render, ends: codes.Unauthenticated},
		"no grant":                                       {claims: producerClaims(workerScopes, nil), command: render, ends: codes.Unauthenticated},
		"a grant of blank entries":                       {claims: producerClaims(workerScopes, []string{"", " "}), command: render, ends: codes.Unauthenticated},
		"a blank entry next to a command":                {claims: producerClaims(workerScopes, []string{" ", render}), command: render},
		"a producer, setting on":                         {claims: producerClaims(nil, nil), promote: true, command: export},
		"a worker, setting on":                           {claims: producerClaims(workerScopes, []string{"cf-logs"}), promote: true, command: "cf-logs"},
		"a binding":                                      {claims: binding, command: render, ends: codes.PermissionDenied},
		"a binding, setting on":                          {claims: binding, promote: true, command: render, ends: codes.PermissionDenied},
		"a topic controller":                             {claims: controller, command: render, ends: codes.PermissionDenied},
		"a topic controller, setting on":                 {claims: controller, promote: true, command: render, ends: codes.PermissionDenied},
		"the producer of a reserved command, setting on": {claims: producerClaims(nil, []string{"cf-logs"}), promote: true, command: "cf-logs", code: "event_type_not_allowed"},
		"an administrator with a grant, setting on":      {claims: producerClaims([]string{auth.ScopeAdmin}, []string{render}), promote: true, command: export},
	} {
		t.Run(name, func(t *testing.T) {
			refusals, err := open(t, refused, mapValidator{tokenOfTest: tc.claims}, tc.promote, tc.command)
			if status.Code(err) != tc.ends {
				t.Fatalf("the stream ended with %v, want %s", err, tc.ends)
			}
			var want []string
			if tc.code != "" {
				want = []string{tc.code}
			}
			if !slices.Equal(refusals, want) {
				t.Fatalf("a Ready for %s was refused with %q, want %q", tc.command, refusals, want)
			}
		})
	}
	// Which validator accepted a token changes none of this.
	for name, tc := range map[string]struct {
		claims *auth.Claims
		ends   codes.Code
	}{
		"a topic controller":              {controller, codes.PermissionDenied},
		"no grant":                        {producerClaims(workerScopes, nil), codes.Unauthenticated},
		"a grant of blank entries":        {producerClaims(workerScopes, []string{"", " "}), codes.Unauthenticated},
		"a blank entry next to a command": {producerClaims(workerScopes, []string{" ", render}), codes.OK},
	} {
		if _, err := open(t, mapValidator{tokenOfTest: tc.claims}, nil, false, render); status.Code(err) != tc.ends {
			t.Errorf("%s, accepted by the worker validator: %v, want %s", name, err, tc.ends)
		}
	}
}

// claimRecorder keeps the commands of every claim the stream makes.
type claimRecorder struct {
	failingBackend
	one, many [][]domain.Command
}

func (r *claimRecorder) AwaitTask(_, _ context.Context, _ string, commands []domain.Command, _ int, _ string) (*domain.Task, error) {
	r.one = append(r.one, commands)
	return &domain.Task{ID: "t"}, nil
}

func (r *claimRecorder) AwaitManyTasks(_, _ context.Context, _ string, commands []domain.Command, _, _ int, _ string) ([]*domain.Task, error) {
	r.many = append(r.many, commands)
	return []*domain.Task{{ID: "t"}}, nil
}

// TestAReadyIsForWhatItRequestsOrWhatTheGrantNames: a Ready that names no
// command is for the ones the grant names, for one task and for several. The
// wildcard names none, so nothing stands in for them.
func TestAReadyIsForWhatItRequestsOrWhatTheGrantNames(t *testing.T) {
	for name, tc := range map[string]struct {
		eventTypes, requested []string
		want                  []domain.Command
	}{
		"it names a command":              {[]string{"a", "b"}, []string{"b"}, []domain.Command{"b"}},
		"it names none":                   {[]string{"a", "b"}, nil, []domain.Command{"a", "b"}},
		"it names only blanks":            {[]string{"a", " "}, []string{"", " "}, []domain.Command{"a"}},
		"the wildcard, and it names one":  {[]string{"*"}, []string{" a "}, []domain.Command{"a"}},
		"the wildcard, and it names none": {[]string{"*"}, nil, nil},
		"the wildcard next to a name":     {[]string{"*", "cf-logs"}, nil, []domain.Command{"cf-logs"}},
	} {
		rec := &claimRecorder{}
		srv := &Server{Scheduler: rec, Results: rec}
		sess := scopedSession(t)
		sess.grant = commandgrant.FromEventTypes(tc.eventTypes)
		for _, count := range []int32{1, 3} {
			srv.handleReady(context.Background(), context.Background(), sess, &workerpb.Ready{Commands: tc.requested, Count: count})
			if e := sent(t, sess).GetError(); e != nil {
				t.Errorf("%s, count %d: refused with %v", name, count, e)
			}
		}
		if want := [][]domain.Command{tc.want}; !reflect.DeepEqual(rec.one, want) || !reflect.DeepEqual(rec.many, want) {
			t.Errorf("%s: one task of %q and several of %q, want %q", name, rec.one, rec.many, tc.want)
		}
	}
}

// TestASessionActsForAWorkerWithAName: Hello names the worker, or the subject
// of the token does. A session with neither does not open.
func TestASessionActsForAWorkerWithAName(t *testing.T) {
	const command = "render"
	hello := func(srv *Server, workerID string) (string, error) {
		stream := &eventStream{ctx: context.Background(), events: []*workerpb.WorkerEvent{
			{Event: &workerpb.WorkerEvent_Hello{Hello: &workerpb.Hello{Token: tokenOfTest, WorkerId: workerID}}},
		}}
		if err := srv.Stream(stream); err != nil || len(stream.sent) != 1 {
			return "", err
		}
		return stream.sent[0].GetHelloAck().GetWorkerId(), nil
	}
	for _, tc := range []struct{ subject, workerID, want string }{
		{subject: "api-key-1", workerID: "", want: "api-key-1"},
		{subject: "api-key-1", workerID: " machine-7 ", want: "machine-7"},
		{subject: "", workerID: "machine-7", want: "machine-7"},
		{subject: "", workerID: ""},
		{subject: "", workerID: "  "},
		{subject: " ", workerID: "\t"},
	} {
		claims := producerClaims([]string{auth.ScopeClaim}, []string{command})
		claims.Subject = tc.subject
		producer := producerClaims(nil, nil)
		producer.Subject = tc.subject
		for name, srv := range map[string]*Server{
			"the worker validator accepts it":   {Validator: mapValidator{tokenOfTest: claims}},
			"the producer validator accepts it": {Validator: mapValidator{}, ProducerValidator: mapValidator{tokenOfTest: claims}},
			"allowProducerAsWorker":             {Validator: mapValidator{}, ProducerValidator: mapValidator{tokenOfTest: producer}, AllowProducerAsWorker: true},
		} {
			got, err := hello(srv, tc.workerID)
			wantStatus := codes.OK
			if tc.want == "" {
				wantStatus = codes.Unauthenticated
			}
			if got != tc.want || status.Code(err) != wantStatus {
				t.Errorf("%s, subject %q and worker_id %q: the session is of %q (%v), want %q and %s", name, tc.subject, tc.workerID, got, err, tc.want, wantStatus)
			}
		}
	}
}

type downValidator struct{}

func (downValidator) Validate(string) (*auth.Claims, error) {
	return nil, &auth.UnavailableError{RetryAfter: time.Second}
}

// TestAnUnavailableValidatorEndsTheStreamAsUnavailable: a token is refused only
// when both validators could look at it.
func TestAnUnavailableValidatorEndsTheStreamAsUnavailable(t *testing.T) {
	worker := mapValidator{tokenOfTest: producerClaims([]string{auth.ScopeClaim}, []string{"*"})}
	producer := mapValidator{tokenOfTest: producerClaims(nil, nil)}
	for name, tc := range map[string]struct {
		worker, producer auth.Validator
		want             codes.Code
	}{
		"the producer validator is down":                     {mapValidator{}, downValidator{}, codes.Unavailable},
		"the worker validator is down, a producer's token":   {downValidator{}, producer, codes.Unavailable},
		"the worker validator is down, a worker's token":     {downValidator{}, worker, codes.OK},
		"the worker validator is down and there is no other": {downValidator{}, nil, codes.Unavailable},
		"neither accepts it":                                 {mapValidator{}, mapValidator{}, codes.Unauthenticated},
		"nobody else to ask":                                 {mapValidator{}, nil, codes.Unauthenticated},
	} {
		if _, err := open(t, tc.worker, tc.producer, false, "render"); status.Code(err) != tc.want {
			t.Errorf("%s: %v, want %s", name, err, tc.want)
		}
	}
	if _, err := (&Server{Validator: worker}).authenticate(context.Background(), "  "); err == nil || errors.Is(err, authclaims.ErrStreamNotAllowed) {
		t.Errorf("a Hello without a token: %v", err)
	}
}
