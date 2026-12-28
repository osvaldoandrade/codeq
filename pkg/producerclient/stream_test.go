package producerclient

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// The creates of the callers share one stream, whose answers can come in any order. When
// it breaks, those without an answer go out again on the next one, in their order and
// under their IDs.
func TestCreatesOnAStream(t *testing.T) {
	onStage(t, 1, 1, func(st *stage) {
		var calls []*produced
		for range 5 {
			calls = append(calls, st.produce(st.t.Context(), CreateRequest{}))
		}
		s := st.open()
		if hello := s.First.GetHello(); !proto.Equal(hello, &producerv1.Hello{Token: "secret"}) {
			t.Errorf("the client said %v", hello)
		}
		var first []*producerv1.CreateTask
		for range calls {
			first = append(first, s.create())
		}
		s.answer(first[3], nil)
		s.answer(first[1], nil)
		for _, i := range []int{1, 3} {
			if id, err := calls[i].wait(t); err != nil || id != first[i].TaskId {
				t.Errorf("Produce returned %q, %v, want %q", id, err, first[i].TaskId)
			}
		}
		s.End(codes.Unavailable)
		s = st.open()
		for _, i := range []int{0, 2, 4} {
			again := s.create()
			if !proto.Equal(again, first[i]) {
				t.Errorf("the client sent %v again as %v", first[i], again)
			}
			s.answer(again, nil)
			if id, err := calls[i].wait(t); err != nil || id != first[i].TaskId {
				t.Errorf("Produce returned %q, %v, want %q", id, err, first[i].TaskId)
			}
		}
	})
}

// An error says whether the task may exist. Only then it comes with an ID, and only with
// the one that the client knows.
func TestWhetherATaskMayExist(t *testing.T) {
	revoked := func(s side) { s.End(codes.PermissionDenied, refusalWith(domain.ErrForbidden)) }
	for name, c := range map[string]struct {
		req CreateRequest
		// lost says that a stream ends without the answer to the create, before the one that
		// refuses it.
		lost   bool
		answer func(st *stage)
		want   error
		exists bool
		id     string // "chosen" is that of the client
	}{
		"refused": {answer: func(st *stage) {
			s := st.open()
			s.answer(s.create(), domain.ErrQueueFull)
		}, want: domain.ErrQueueFull},
		"refused after a try without an answer": {lost: true, answer: func(st *stage) {
			s := st.open()
			s.answer(s.create(), domain.ErrQueueFull)
		}, want: domain.ErrQueueFull, exists: true, id: "chosen"},
		"refused after a try without an answer, with an ID": {req: CreateRequest{TaskID: "mine"}, lost: true, answer: func(st *stage) {
			s := st.open()
			s.answer(s.create(), domain.ErrQueueFull)
		}, want: domain.ErrQueueFull, exists: true, id: "mine"},
		"refused after a try without an answer, with a key": {req: CreateRequest{IdempotencyKey: "mine"}, lost: true, answer: func(st *stage) {
			s := st.open()
			s.answer(s.create(), domain.ErrQueueFull)
		}, want: domain.ErrQueueFull, exists: true},
		"the token was revoked":                             {lost: true, answer: func(st *stage) { revoked(side{st.Next()}) }, want: domain.ErrForbidden, exists: true, id: "chosen"},
		"the token was revoked before":                      {answer: func(st *stage) { revoked(side{st.Next()}) }, want: domain.ErrForbidden},
		"no answer in time":                                 {answer: func(st *stage) { st.open().create() }, want: context.DeadlineExceeded, exists: true, id: "chosen"},
		"nobody has asked for it in time":                   {answer: func(st *stage) { st.Node(1).Stop() }, want: context.DeadlineExceeded},
		"nobody has asked for it in time after a first try": {lost: true, answer: func(st *stage) { st.Node(1).Stop() }, want: context.DeadlineExceeded, exists: true, id: "chosen"},
		"the server does not know in time": {answer: func(st *stage) {
			for s := st.open(); ; {
				task := s.create()
				s.answer(task, domain.ErrInternal)
				synctest.Wait()
				if time.Sleep(10 * time.Second); len(s.Got) == 0 {
					return
				}
			}
		}, want: domain.ErrInternal, exists: true, id: "chosen"},
		"the client is closed": {answer: func(st *stage) {
			st.open().create()
			_ = st.Close()
		}, want: remote.ErrClosed, exists: true, id: "chosen"},
	} {
		t.Run(name, func(t *testing.T) {
			onStage(t, 1, 1, func(st *stage) {
				ctx, cancel := context.WithTimeout(st.t.Context(), 10*time.Second)
				defer cancel()
				call := st.produce(ctx, c.req)
				if c.lost {
					s := st.open()
					s.create()
					s.End(codes.Unavailable)
				}
				c.answer(st)
				id, err := call.wait(t)
				if !errors.Is(err, c.want) || errors.Is(err, domain.ErrOutcomeUnknown) != c.exists || !strings.HasPrefix(err.Error(), "producerclient: ") {
					t.Errorf("Produce returned %v", err)
				}
				if c.id == "chosen" && domain.ValidTaskID(id) {
					id = "chosen"
				}
				if id != c.id {
					t.Errorf("Produce returned the ID %q, want %q", id, c.id)
				}
			})
		})
	}
}

// A create whose shard has no leader for now is sent again: to the next node if there is
// one, and to the same one after what it has asked for otherwise.
func TestACreateWithoutALeader(t *testing.T) {
	onStage(t, 3, 3, func(st *stage) {
		call := st.produce(st.t.Context(), CreateRequest{})
		s := st.open()
		task := s.create()
		began := time.Now()
		s.answer(task, domain.ErrLeaderUnavailable)
		next := st.open()
		if next.Node == s.Node {
			t.Error("the client has gone to the node that has refused the create")
		}
		if took := time.Since(began); took > 100*time.Millisecond {
			t.Errorf("the client has gone to the next node after %v", took)
		}
		again := next.create()
		if again.TaskId != task.TaskId || again.Seq == task.Seq {
			t.Errorf("the client sent %v again as %v", task, again)
		}
		next.answer(again, nil)
		if id, err := call.wait(t); err != nil || id != task.TaskId {
			t.Errorf("Produce returned %q, %v", id, err)
		}
		s.Closed()
	})
	onStage(t, 1, 1, func(st *stage) {
		call := st.produce(st.t.Context(), CreateRequest{})
		s := st.open()
		began := time.Now()
		for range 3 {
			s.answer(s.create(), domain.ErrLeaderUnavailable)
		}
		s.answer(s.create(), nil)
		if _, err := call.wait(t); err != nil {
			t.Errorf("Produce returned %v", err)
		}
		if took := time.Since(began); took < 3*time.Second || took > 4*time.Second {
			t.Errorf("the create was sent four times within %v", took)
		}
	})
}

// A node that leads nothing names the leader, and what it has not answered goes there.
func TestTheClientFollowsTheLeader(t *testing.T) {
	onStage(t, 2, 1, func(st *stage) {
		first := st.produce(st.t.Context(), CreateRequest{})
		s := side{st.Node(1).Next()}
		s.notLeader(st.Node(2).Address)
		s = st.openAt(2)
		s.answer(s.create(), nil)
		if _, err := first.wait(t); err != nil {
			t.Errorf("Produce returned %v", err)
		}

		second, third := st.produce(st.t.Context(), CreateRequest{}), st.produce(st.t.Context(), CreateRequest{})
		s.answer(s.create(), nil)
		left := s.create()
		s.notLeader(st.Node(1).Address)
		s = st.openAt(1)
		if again := s.create(); !proto.Equal(again, left) {
			t.Errorf("the client sent %v again as %v", left, again)
		} else {
			s.answer(again, domain.ErrQueueFull)
		}
		if _, err := second.wait(t); err != nil {
			t.Errorf("Produce returned %v", err)
		}
		// The first of the nodes has said that it has not done it.
		if id, err := third.wait(t); id != "" || !errors.Is(err, domain.ErrQueueFull) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Errorf("Produce returned %q, %v", id, err)
		}

		// One that is told to go does so at once, and gets the answers of the old node.
		fourth := st.produce(st.t.Context(), CreateRequest{})
		late := s.create()
		s.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_Drain{Drain: &producerv1.Drain{GraceSeconds: 30, LeaderAddr: st.Node(2).Address}}})
		other := st.openAt(2)
		fifth := st.produce(st.t.Context(), CreateRequest{})
		other.answer(other.create(), nil)
		if _, err := fifth.wait(t); err != nil {
			t.Errorf("Produce returned %v", err)
		}
		s.answer(late, nil)
		if id, err := fourth.wait(t); err != nil || id != late.TaskId {
			t.Errorf("Produce returned %q, %v", id, err)
		}
		s.Closed()
	})
}

// A batch is one message, and its creates have an answer each. Those that may still be
// created go into the next batch.
func TestABatchOnAStream(t *testing.T) {
	onStage(t, 1, 1, func(st *stage) {
		var results []BatchResult
		var err error
		over := make(chan struct{})
		go func() {
			defer close(over)
			results, err = st.ProduceBatch(st.t.Context(), []CreateRequest{
				{Command: "WORK", TaskID: "a"},
				{Command: "WORK", TaskID: "b"},
				{Command: "WORK", Payload: []byte("no JSON")},
				{Command: "WORK", IdempotencyKey: "c"},
				{Command: "WORK", TaskID: "d"},
				{Command: "WORK", ConcurrencyKey: "k", IdempotencyKey: "e"},
				{Command: "WORK", ConcurrencyKey: "k", IdempotencyKey: "f"},
			})
		}()
		s := st.open()
		names := func(tasks []*producerv1.CreateTask) string {
			var all []string
			for _, task := range tasks {
				all = append(all, task.TaskId+task.IdempotencyKey)
			}
			return strings.Join(all, " ")
		}
		tasks := s.batch()
		if got := names(tasks); got != "a b c d e f" {
			t.Errorf("the batch has %s", got)
		}
		s.answerAll(tasks, map[int]*domain.Error{1: domain.ErrLeaderUnavailable, 2: domain.ErrOutcomeUnknown, 3: domain.ErrTaskIDConflict, 4: domain.ErrLeaderUnavailable})
		again := s.batch()
		if got := names(again); got != "b c" {
			t.Errorf("the next batch has %s", got)
		}
		if again[0].Seq == tasks[1].Seq {
			t.Error("a create has the number that it had before on this stream")
		}
		s.answerAll(again, map[int]*domain.Error{1: domain.ErrQueueFull})
		<-over
		if len(results) != 7 {
			t.Fatalf("there are %d results: %v", len(results), results)
		}
		for i, want := range []struct {
			id     string
			err    error
			exists bool
		}{
			{id: "a"},
			{id: "b"},
			{err: domain.ErrInvalidRequest},
			{err: domain.ErrQueueFull, exists: true},
			{err: domain.ErrTaskIDConflict},
			{err: domain.ErrLeaderUnavailable},
			{id: "t-f"},
		} {
			if got := results[i]; got.TaskID != want.id || !errors.Is(got.Err, want.err) || errors.Is(got.Err, domain.ErrOutcomeUnknown) != want.exists {
				t.Errorf("result %d is %q, %v, want %+v", i, got.TaskID, got.Err, want)
			}
		}
		if !errors.Is(err, domain.ErrInvalidRequest) || err.Error() != "producerclient: 4 of 7 creates failed, first that of request 2: invalid_request: the payload is not JSON" {
			t.Errorf("the error is %v", err)
		}

		// A batch without an answer goes out again as it was.
		over = make(chan struct{})
		go func() {
			defer close(over)
			results, err = st.ProduceBatch(st.t.Context(), []CreateRequest{{Command: "WORK"}, {Command: "WORK"}})
		}()
		tasks = s.batch()
		s.End(codes.Unavailable)
		s = st.open()
		if again := s.batch(); !slices.EqualFunc(again, tasks, func(a, b *producerv1.CreateTask) bool { return proto.Equal(a, b) }) {
			t.Errorf("the client sent %v again as %v", tasks, again)
		}
		s.answerAll(tasks, nil)
		if <-over; err != nil || results[0].TaskID != tasks[0].TaskId || results[1].TaskID != tasks[1].TaskId {
			t.Errorf("the results are %v, %v", results, err)
		}

		if results, err := st.ProduceBatch(st.t.Context(), nil); len(results) != 0 || err != nil {
			t.Errorf("a batch of nothing returned %v, %v", results, err)
		}
	})
}

// An answer that is not for all creates of a batch says nothing about any of them.
func TestAnAnswerThatDoesNotFit(t *testing.T) {
	onStage(t, 1, 1, func(st *stage) {
		ctx, cancel := context.WithTimeout(st.t.Context(), 5*time.Second)
		defer cancel()
		go func() {
			for s := range st.streams() {
				tasks := s.batch()
				s.answerAll(tasks[:1], nil)
			}
		}()
		results, err := st.ProduceBatch(ctx, []CreateRequest{{Command: "WORK", TaskID: "a"}, {Command: "WORK", TaskID: "b"}})
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "10.0.0.1:9091 has answered 1 of 2 creates") {
			t.Errorf("ProduceBatch returned %v", err)
		}
		if len(results) != 2 || results[0].TaskID != "a" || !errors.Is(results[0].Err, domain.ErrOutcomeUnknown) {
			t.Errorf("the results are %v", results)
		}
	})
}

func TestCancelOnAStream(t *testing.T) {
	acked := func(s side, status string, why *domain.Error) string {
		event := s.Next().GetCancel()
		ack := &producerv1.CancelAck{Seq: event.GetSeq(), Ok: why == nil, TaskId: event.GetTaskId(), Status: status}
		if why != nil {
			ack.Refusal = refusalWith(why)
		}
		s.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_CancelAck{CancelAck: ack}})
		return event.GetTaskId() + " " + event.GetReason()
	}
	onStage(t, 2, 2, func(st *stage) {
		var status domain.TaskStatus
		var err error
		cancel := func(reason string) chan struct{} {
			over := make(chan struct{})
			go func() {
				defer close(over)
				status, err = st.Cancel(st.t.Context(), "a", reason)
			}()
			return over
		}
		over := cancel("a new order\xff")
		s := st.open()
		if got := acked(s, "CANCELLED", nil); got != "a a new order\uFFFD" {
			t.Errorf("the client sent the cancel %q", got)
		}
		if <-over; status != domain.StatusCancelled || err != nil {
			t.Errorf("Cancel returned %q, %v", status, err)
		}
		for _, why := range []*domain.Error{domain.ErrTaskAlreadyFinished, domain.ErrTaskNotFound, domain.ErrRateLimited} {
			over = cancel("")
			acked(s, "", why)
			if <-over; status != "" || !errors.Is(err, why) || errors.Is(err, domain.ErrOutcomeUnknown) {
				t.Errorf("Cancel returned %q, %v, want %v", status, err, why)
			}
		}

		// It is sent again to another node, and after a stream that has ended.
		over = cancel("")
		acked(s, "", domain.ErrLeaderUnavailable)
		other := st.open()
		if other.Node == s.Node {
			t.Error("the cancel went to the same node")
		}
		other.Next()
		other.End(codes.Unavailable)
		acked(st.open(), "IN_PROGRESS", nil)
		if <-over; status != domain.StatusInProgress || err != nil {
			t.Errorf("Cancel returned %q, %v", status, err)
		}
	})
	onStage(t, 1, 1, func(st *stage) {
		ctx, cancel := context.WithTimeout(st.t.Context(), time.Second)
		defer cancel()
		if _, err := st.Cancel(ctx, "a/b", ""); !errors.Is(err, domain.ErrInvalidRequest) || st.Node(1).Tries() > 0 {
			t.Errorf("a task without an ID was cancelled: %v", err)
		}
		go func() { st.open().Next() }()
		if _, err := st.Cancel(ctx, "a", ""); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Errorf("Cancel returned %v", err)
		}
	})
}

// A stream can tell the client things that it does not know, and goes on.
func TestEventsThatNobodyWaitsFor(t *testing.T) {
	onStage(t, 1, 1, func(st *stage) {
		call := st.produce(st.t.Context(), CreateRequest{})
		s := st.open()
		task := s.create()
		for _, event := range []*producerv1.ServerEvent{
			{},
			{Event: &producerv1.ServerEvent_CreateAck{CreateAck: &producerv1.CreateAck{Seq: 99, Ok: true}}},
			{Event: &producerv1.ServerEvent_CreateAckBatch{CreateAckBatch: &producerv1.CreateAckBatch{}}},
			{Event: &producerv1.ServerEvent_Error{Error: &producerv1.ServerError{Refusal: refusalWith(domain.ErrInvalidRequest)}}},
		} {
			s.Send(event)
		}
		s.answer(task, nil)
		if id, err := call.wait(t); err != nil || id != task.TaskId {
			t.Errorf("Produce returned %q, %v", id, err)
		}
	})
}

// What answers the Hello with something else is no node that takes creates. The client goes
// on to look for one.
func TestAStrangeGreeting(t *testing.T) {
	onStage(t, 1, 1, func(st *stage) {
		call := st.produce(st.t.Context(), CreateRequest{})
		s := side{st.Next()}
		s.answer(&producerv1.CreateTask{TaskId: "a"}, nil)
		next := st.open()
		next.answer(next.create(), nil)
		if id, err := call.wait(t); err != nil || id == "" || id == "a" {
			t.Errorf("Produce returned %q, %v", id, err)
		}
	})
}

// A server before v0.9.0 has no such stream, and says so at once.
func TestAServerWithoutTheStream(t *testing.T) {
	onStage(t, 1, 1, func(st *stage) {
		go func() { st.Next().End(codes.Unimplemented) }()
		if _, err := st.Produce(st.t.Context(), CreateRequest{Command: "WORK"}); err == nil || !strings.Contains(err.Error(), "10.0.0.1:9091 is not the producer stream of a codeQ server of v0.9.0 or later") {
			t.Errorf("Produce returned %v", err)
		}
	})
}
