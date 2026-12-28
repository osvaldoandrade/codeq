package producer

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestStreamCreatesAreHeldToTheLimits: a create or a batch over a limit gets
// the code of the same request over HTTP, on every ack, and creates nothing.
func TestStreamCreatesAreHeldToTheLimits(t *testing.T) {
	declared := limits.Limits{MaxBodyBytes: 100, MaxCreateBatch: 3}
	task := func(seq uint64, size int) *producerv1.CreateTask {
		return &producerv1.CreateTask{Seq: seq, Command: "render", Payload: bytes.Repeat([]byte("1"), size)}
	}
	for _, tc := range []struct {
		name  string
		tasks []*producerv1.CreateTask
		want  string // the code of every ack, empty when the tasks are created
	}{
		{"payload at the limit", []*producerv1.CreateTask{task(1, 100)}, ""},
		{"payload over the limit", []*producerv1.CreateTask{task(1, 101)}, domain.ErrPayloadTooLarge.Code},
		{"batch at both limits", []*producerv1.CreateTask{task(1, 40), task(2, 40), task(3, 20)}, ""},
		{"payloads of a batch over the limit together", []*producerv1.CreateTask{task(1, 60), task(2, 60)}, domain.ErrPayloadTooLarge.Code},
		{"batch with too many tasks", []*producerv1.CreateTask{task(1, 1), nil, task(3, 1), task(4, 1)}, domain.ErrInvalidRequest.Code},
	} {
		creator := &recordingCreator{}
		srv := New(oneByOne{creator}, nil, nil)
		srv.Limits = declared
		answers := map[string][]*producerv1.CreateAck{"batch": srv.processBatch(context.Background(), &streamSession{}, tc.tasks)}
		created := len(tc.tasks)
		if len(tc.tasks) == 1 {
			answers["single"] = []*producerv1.CreateAck{srv.processCreate(context.Background(), &streamSession{}, tc.tasks[0])}
			created = 2
		}
		for form, acks := range answers {
			if len(acks) != len(tc.tasks) {
				t.Fatalf("%s, %s: %d acks for %d tasks", tc.name, form, len(acks), len(tc.tasks))
			}
			for i, ack := range acks {
				if ack.GetRefusal().GetCode() != tc.want || ack.Ok != (tc.want == "") || ack.Seq != tc.tasks[i].GetSeq() {
					t.Errorf("%s, %s: ack %d is %+v, want the code %q", tc.name, form, i, ack, tc.want)
				}
			}
		}
		if tc.want != "" {
			created = 0
		}
		if got := len(creator.created()); got != created {
			t.Errorf("%s: %d tasks created, want %d", tc.name, got, created)
		}
	}
}

// TestStreamCreatesHoldCommandsToTheRule: a create under a name outside the
// rule gets the code it gets over HTTP. The stream still takes the spaces
// around a command off first.
func TestStreamCreatesHoldCommandsToTheRule(t *testing.T) {
	creator := &recordingCreator{}
	srv := New(oneByOne{creator}, nil, nil)
	for command, want := range map[string]string{
		" render ":               "",
		"ws-1:job@7+x":           "",
		"reports/daily":          domain.ErrInvalidRequest.Code,
		"send mail":              domain.ErrInvalidRequest.Code,
		strings.Repeat("a", 201): domain.ErrInvalidRequest.Code,
		"":                       domain.ErrInvalidRequest.Code,
	} {
		if ack := srv.processCreate(context.Background(), &streamSession{}, &producerv1.CreateTask{Command: command}); ack.GetRefusal().GetCode() != want || ack.Ok != (want == "") {
			t.Errorf("create under %q: %v, want the code %q", command, ack, want)
		}
	}
	if got := creator.created(); !slices.Equal(got, []string{"render", "ws-1:job@7+x"}) {
		t.Errorf("creates that reached the scheduler: %q", got)
	}
}
