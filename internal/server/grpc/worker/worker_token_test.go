package worker

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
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
func open(t *testing.T, worker, producer auth.Validator, command string) ([]string, error) {
	t.Helper()
	srv := New(failingBackend{}, failingBackend{}, worker, nil, 60)
	srv.ProducerValidator = producer
	stream := &eventStream{ctx: context.Background(), events: []*workerv1.WorkerEvent{
		{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: tokenOfTest}}},
		{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}}}},
	}}
	err := srv.Stream(stream)
	var refusals []string
	for _, ev := range stream.sent {
		for _, why := range refusalsIn(ev) {
			refusals = append(refusals, why.GetCode())
		}
	}
	return refusals, err
}

func producerClaims(scopes, eventTypes []string) *auth.Claims {
	return &auth.Claims{Subject: "api-key-1", Scopes: scopes, EventTypes: eventTypes, Raw: map[string]any{"tid": "acme"}}
}

func TestTheStreamTakesTheTokensTheWorkerRoutesTake(t *testing.T) {
	const render, export, reserved = "render", "export", "cf-logs"
	workerScopes := []string{auth.ScopeClaim, auth.ScopeResult}
	controller := producerClaims(append(slices.Clone(workerScopes), auth.ScopeTopicsManage), []string{"*"})
	binding := producerClaims([]string{authclaims.PublishScope}, []string{render})
	refused := mapValidator{}
	for name, tc := range map[string]struct {
		claims  *auth.Claims
		command string
		// ends is the status of the stream; code is what a Ready got on a
		// stream that opened, "" for a claim that was made.
		ends codes.Code
		code string
	}{
		"worker scopes and a grant":          {claims: producerClaims(workerScopes, []string{render}), command: render},
		"a reserved command in the grant":    {claims: producerClaims(workerScopes, []string{reserved}), command: reserved},
		"a command outside the grant":        {claims: producerClaims(workerScopes, []string{render}), command: export, code: "event_type_not_allowed"},
		"a grant without the scope to claim": {claims: producerClaims([]string{auth.ScopeNack}, []string{render}), command: render, code: "forbidden"},
		"a producer":                         {claims: producerClaims(nil, nil), command: render, ends: codes.PermissionDenied},
		"the producer of a reserved command": {claims: producerClaims(nil, []string{reserved}), command: reserved, ends: codes.PermissionDenied},
		"no worker scope":                    {claims: producerClaims([]string{auth.ScopeAdmin}, []string{render}), command: render, ends: codes.PermissionDenied},
		"no grant":                           {claims: producerClaims(workerScopes, nil), command: render, ends: codes.PermissionDenied},
		"a grant of blank entries":           {claims: producerClaims(workerScopes, []string{"", " "}), command: render, ends: codes.PermissionDenied},
		"a blank entry next to a command":    {claims: producerClaims(workerScopes, []string{" ", render}), command: render},
		"a binding":                          {claims: binding, command: render, ends: codes.PermissionDenied},
		"a topic controller":                 {claims: controller, command: render, ends: codes.PermissionDenied},
	} {
		t.Run(name, func(t *testing.T) {
			refusals, err := open(t, refused, mapValidator{tokenOfTest: tc.claims}, tc.command)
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
		"no grant":                        {producerClaims(workerScopes, nil), codes.PermissionDenied},
		"a grant of blank entries":        {producerClaims(workerScopes, []string{"", " "}), codes.PermissionDenied},
		"a blank entry next to a command": {producerClaims(workerScopes, []string{" ", render}), codes.OK},
	} {
		if _, err := open(t, mapValidator{tokenOfTest: tc.claims}, nil, render); status.Code(err) != tc.ends {
			t.Errorf("%s, accepted by the worker validator: %v, want %s", name, err, tc.ends)
		}
	}
}

// TestAWorkerIsToldWhatItsTokenLacks: a valid token that is no worker's is forbidden,
// whichever validator has accepted it, and a new one of the same kind would be too. The
// service with the old name goes on saying that the token is not valid.
func TestAWorkerIsToldWhatItsTokenLacks(t *testing.T) {
	claim, grant := []string{auth.ScopeClaim}, []string{"render"}
	anotherScope := producerClaims([]string{auth.ScopeAdmin}, grant)
	accepted := func(claims *auth.Claims) mapValidator { return mapValidator{tokenOfTest: claims} }
	notValid := session{ends: codes.Unauthenticated, refusal: domain.ErrUnauthorized.Code, text: "invalid token"}
	for name, tc := range map[string]struct {
		worker mapValidator
		// producer is nil for a server without one.
		producer auth.Validator
		lacks    error
	}{
		"no grant":                                    {accepted(producerClaims(claim, nil)), nil, errNoEventTypes},
		"no grant, refused as a producer's":           {accepted(producerClaims(claim, nil)), mapValidator{}, errNoEventTypes},
		"no grant, a producer's":                      {nil, accepted(producerClaims(claim, nil)), errNoEventTypes},
		"no grant, for both":                          {accepted(producerClaims(claim, nil)), accepted(producerClaims(claim, nil)), errNoEventTypes},
		"a blank grant, a producer's":                 {nil, accepted(producerClaims(claim, []string{" "})), errNoEventTypes},
		"nothing at all, a producer's":                {nil, accepted(producerClaims(nil, nil)), errNoEventTypes},
		"no scope":                                    {accepted(producerClaims(nil, grant)), nil, errNoScope},
		"no scope, a producer's":                      {nil, accepted(producerClaims(nil, grant)), errNoScope},
		"another scope, a producer's":                 {nil, accepted(anotherScope), errNoWorkerScope},
		"no grant, and as a producer's another scope": {accepted(producerClaims(claim, nil)), accepted(anotherScope), errNoWorkerScope},
	} {
		srv := &Server{Validator: tc.worker, ProducerValidator: tc.producer}
		want := session{ends: codes.PermissionDenied, refusal: domain.ErrForbidden.Code, text: tc.lacks.Error()}
		if got := hello(srv, "", false); got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
		if got := hello(srv, "", true); got != notValid {
			t.Errorf("%s, on the old name: %+v, want %+v", name, got, notValid)
		}
	}
	// A validator that accepts a token and returns no claims has not said what it lacks.
	for _, srv := range []*Server{
		{Validator: accepted(nil)},
		{Validator: mapValidator{}, ProducerValidator: accepted(nil)},
	} {
		if got := hello(srv, "", false); got != notValid {
			t.Errorf("accepted without claims: %+v, want %+v", got, notValid)
		}
	}
	// A token of the worker validator opens the stream with any scope. What the scope does
	// not cover is refused one by one.
	if got := hello(&Server{Validator: accepted(anotherScope)}, "", false); got != (session{worker: anotherScope.Subject}) {
		t.Errorf("a worker's token with another scope: %+v, want a session", got)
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
			if why := refusalsIn(ask(t, srv, sess, &workerv1.Ready{Commands: tc.requested, Count: count})); why != nil {
				t.Errorf("%s, count %d: refused with %v", name, count, why)
			}
		}
		if want := [][]domain.Command{tc.want}; !reflect.DeepEqual(rec.one, want) || !reflect.DeepEqual(rec.many, want) {
			t.Errorf("%s: one task of %q and several of %q, want %q", name, rec.one, rec.many, tc.want)
		}
	}
}

// session is what became of a Hello: whose the session is, or why there is none.
type session struct {
	worker, refusal, text string
	ends                  codes.Code
}

// hello opens a stream for a worker of this name, under the name of the service in v1
// or under the old one.
func hello(srv *Server, workerID string, old bool) session {
	srv.Logger = slog.New(slog.DiscardHandler)
	stream := &eventStream{ctx: context.Background(), events: []*workerv1.WorkerEvent{
		{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: tokenOfTest, WorkerId: workerID}}},
	}}
	end := status.Convert(srv.open(stream, old))
	got := session{ends: end.Code(), text: end.Message()}
	for _, detail := range end.Details() {
		if why, ok := detail.(*workerv1.Refusal); ok {
			got.refusal = why.GetCode()
		}
	}
	if len(stream.sent) > 0 {
		got.worker = stream.sent[0].GetHelloAck().GetWorkerId()
	}
	return got
}

// TestASessionActsForAWorkerWithAName: Hello names the worker, or the subject of the
// token does. A session with neither does not open. v1 has a rule for the name in Hello.
// The service with the old name takes the ones that it has always taken, and nothing
// holds the subject to the rule: the issuer of the token chose it.
func TestASessionActsForAWorkerWithAName(t *testing.T) {
	const machine, key = "machine-7", "api-key-1"
	longest := strings.Repeat("w", domain.MaxWorkerIDLength)
	is := func(worker string) session { return session{worker: worker} }
	noName := "a worker token must name its subject, or Hello its worker_id"
	nameless := session{ends: codes.PermissionDenied, refusal: domain.ErrForbidden.Code, text: noName}
	before := session{ends: codes.Unauthenticated, refusal: domain.ErrUnauthorized.Code, text: noName}
	misnamed := session{
		ends: codes.InvalidArgument, refusal: domain.ErrInvalidRequest.Code,
		text: "invalid worker_id (use 1 to 255 printable ASCII characters, with no space at either end)",
	}
	for _, tc := range []struct {
		subject, workerID string
		v1, old           session
	}{
		{key, "", is(key), is(key)},
		{key, machine, is(machine), is(machine)},
		{"", machine, is(machine), is(machine)},
		{key, longest, is(longest), is(longest)},
		{key, longest + "w", misnamed, is(longest + "w")},
		{key, " " + machine + " ", misnamed, is(machine)},
		{key, "wörker", misnamed, is("wörker")},
		{key, "  ", misnamed, is(key)},
		{"clé", "", is("clé"), is("clé")},
		{"", "", nameless, before},
		{"", "  ", misnamed, before},
		{" ", "", nameless, before},
		{" ", "\t", misnamed, before},
	} {
		claims := producerClaims([]string{auth.ScopeClaim}, []string{"render"})
		claims.Subject = tc.subject
		for name, srv := range map[string]*Server{
			"the worker validator accepts it":   {Validator: mapValidator{tokenOfTest: claims}},
			"the producer validator accepts it": {Validator: mapValidator{}, ProducerValidator: mapValidator{tokenOfTest: claims}},
		} {
			for old, want := range map[bool]session{false: tc.v1, true: tc.old} {
				if got := hello(srv, tc.workerID, old); got != want {
					t.Errorf("%s, subject %q and worker_id %q, old name %t: %+v, want %+v", name, tc.subject, tc.workerID, old, got, want)
				}
			}
		}
	}
}

// Only a client with a token hears what is wrong with its name.
func TestTheTokenIsCheckedBeforeTheNameOfTheWorker(t *testing.T) {
	want := session{ends: codes.Unauthenticated, refusal: domain.ErrUnauthorized.Code, text: "invalid token"}
	if got := hello(&Server{Validator: mapValidator{}}, "wörker", false); got != want {
		t.Errorf("a bad name with a bad token: %+v, want %+v", got, want)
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
		if _, err := open(t, tc.worker, tc.producer, "render"); status.Code(err) != tc.want {
			t.Errorf("%s: %v, want %s", name, err, tc.want)
		}
	}
	if _, err := (&Server{Validator: worker}).authenticate(context.Background(), "  "); err == nil || errors.Is(err, authclaims.ErrStreamNotAllowed) {
		t.Errorf("a Hello without a token: %v", err)
	}
}
