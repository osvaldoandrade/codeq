package producer

import (
	"context"
	"errors"
	"io"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Access-security finding 7 (CFP-122 contracts §8): a producer stream whose
// grant does not name a reserved cf- command exactly never creates it, single
// or batched; a batch holding one is refused whole.

type tokenValidator map[string]*auth.Claims

func (m tokenValidator) Validate(token string) (*auth.Claims, error) {
	if claims, ok := m[token]; ok {
		return claims, nil
	}
	return nil, errors.New("invalid token")
}

type recordingCreator struct {
	mu       sync.Mutex
	commands []string
}

func (r *recordingCreator) CreateTask(_ context.Context, cmd domain.Command, _ string, _ int, _ string, _ int, _, _, _ string, _ time.Time, _ int, _ string) (*domain.Task, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands = append(r.commands, string(cmd))
	return &domain.Task{ID: "t-" + string(cmd), Command: cmd}, nil
}

func (r *recordingCreator) created() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]string(nil), r.commands...)
	sort.Strings(out)
	return out
}

// fakeStream replays a fixed event list, then io.EOF, and records sends.
type fakeStream struct {
	grpc.ServerStream
	ctx    context.Context
	events []*producerv1.ProducerEvent
	mu     sync.Mutex
	sent   []*producerv1.ServerEvent
}

func (f *fakeStream) Context() context.Context { return f.ctx }

func (f *fakeStream) Recv() (*producerv1.ProducerEvent, error) {
	if len(f.events) == 0 {
		return nil, io.EOF
	}
	ev := f.events[0]
	f.events = f.events[1:]
	return ev, nil
}

func (f *fakeStream) Send(ev *producerv1.ServerEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, ev)
	return nil
}

func (f *fakeStream) acks() []*producerv1.CreateAck {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*producerv1.CreateAck
	for _, ev := range f.sent {
		switch e := ev.Event.(type) {
		case *producerv1.ServerEvent_CreateAck:
			out = append(out, e.CreateAck)
		case *producerv1.ServerEvent_CreateAckBatch:
			out = append(out, e.CreateAckBatch.Acks...)
		}
	}
	return out
}

// codesOf returns the code of each ack, "" for a task that was created.
func codesOf(acks []*producerv1.CreateAck) []string {
	codes := make([]string, len(acks))
	for i, ack := range acks {
		codes[i] = ack.GetRefusal().GetCode()
	}
	return codes
}

func runStream(t *testing.T, claims *auth.Claims, events ...*producerv1.ProducerEvent) (*recordingCreator, *fakeStream) {
	t.Helper()
	creator := &recordingCreator{}
	s := New(oneByOne{creator}, tokenValidator{"tok": claims}, nil)
	all := append([]*producerv1.ProducerEvent{{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: "tok"}}}}, events...)
	stream := &fakeStream{ctx: context.Background(), events: all}
	if err := s.Stream(stream); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	return creator, stream
}

func create(seq uint64, cmd string) *producerv1.ProducerEvent {
	return &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: &producerv1.CreateTask{Seq: seq, Command: cmd, Payload: []byte(`1`)}}}
}

func batch(cmds ...string) *producerv1.ProducerEvent {
	tasks := make([]*producerv1.CreateTask, len(cmds))
	for i, cmd := range cmds {
		tasks[i] = &producerv1.CreateTask{Seq: uint64(100 + i), Command: cmd, Payload: []byte(`1`), DelaySeconds: 5}
	}
	return &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_CreateBatch{CreateBatch: &producerv1.CreateTaskBatch{Tasks: tasks}}}
}

func nonNamingGrants() map[string]*auth.Claims {
	tenant := map[string]any{"tenantId": "local-tenant"}
	return map[string]*auth.Claims{
		"wildcard":     {Subject: "legacy", EventTypes: []string{"*"}, Raw: tenant},
		"legacy admin": {Subject: "codefoundry:workload:x", Scopes: []string{"codeq:admin"}, Raw: tenant},
		"other name":   {Subject: "logs", EventTypes: []string{"cf-logs"}, Raw: tenant},
	}
}

func TestStream_NonNamingGrantCannotCreateReservedCommand(t *testing.T) {
	for name, claims := range nonNamingGrants() {
		creator, stream := runStream(t, claims, create(1, "cf-communications"), create(2, " CF-Communications"), create(3, "GENERATE_MASTER"))
		if got := creator.created(); len(got) != 1 || got[0] != "GENERATE_MASTER" {
			t.Fatalf("%s: created %v, want only GENERATE_MASTER", name, got)
		}
		for _, ack := range stream.acks() {
			if ack.Seq != 3 && (ack.Ok || ack.GetRefusal().GetCode() != "event_type_not_allowed") {
				t.Fatalf("%s: ack %+v, want event_type_not_allowed", name, ack)
			}
		}
	}
}

func TestStream_BatchWithReservedCommandRefusedWhole(t *testing.T) {
	for name, claims := range nonNamingGrants() {
		creator, stream := runStream(t, claims, batch("GENERATE_MASTER", "topic-a", "cf-communications"))
		if got := creator.created(); len(got) != 0 {
			t.Fatalf("%s: created %v, want nothing", name, got)
		}
		acks := stream.acks()
		if len(acks) != 3 {
			t.Fatalf("%s: %d acks, want 3", name, len(acks))
		}
		for _, ack := range acks {
			if ack.Ok {
				t.Fatalf("%s: ack %+v accepted", name, ack)
			}
		}
		if codes := codesOf(acks); !slices.Equal(codes, []string{"batch_refused", "batch_refused", "event_type_not_allowed"}) {
			t.Fatalf("%s: acks %+v; want batch_refused twice and event_type_not_allowed for the reserved item", name, acks)
		}
	}
}

func TestStream_NamingGrantStillCreatesReservedCommand(t *testing.T) {
	claims := &auth.Claims{Subject: "logs", EventTypes: []string{"cf-logs"}, Raw: map[string]any{"tenantId": "local-tenant"}}
	creator, stream := runStream(t, claims, create(1, "cf-logs"), batch("cf-logs", "GENERATE_MASTER"))
	if got := creator.created(); len(got) != 3 {
		t.Fatalf("created %v, want three", got)
	}
	for _, ack := range stream.acks() {
		if !ack.Ok {
			t.Fatalf("ack %+v refused", ack)
		}
	}
}
