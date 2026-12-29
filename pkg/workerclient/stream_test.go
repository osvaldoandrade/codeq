package workerclient

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// done is a handler with nothing to do.
func done(context.Context, Task) Result { return Completed(nil) }

func TestAWorkerOnAStream(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{WorkerID: "me", Commands: []string{"WORK", "PLAY"}, Concurrency: 2, BatchSize: 3, LeaseSeconds: 30}, takes(time.Second, Completed(nil)))
		s := st.node(1).open()
		if want := (&workerv1.Hello{Token: "secret", WorkerId: "me"}); !proto.Equal(s.hello(), want) {
			t.Errorf("the worker said %v, want %v", s.hello(), want)
		}
		if got, want := s.ready(2), (&workerv1.Ready{Commands: []string{"WORK", "PLAY"}, LeaseSeconds: 30, Count: 3}); !proto.Equal(got, want) {
			t.Errorf("the worker asked for %v, want %v", got, want)
		}
		s.Quiet(24 * time.Hour) // however long no task comes

		s.hand("a", "b")
		began := time.Now()
		s.about("a")
		_, readys := s.about("b")
		s.ready(1 - readys)
		if took := time.Since(began); took != 2*time.Second {
			t.Errorf("a batch of two took %v, want the time of two handlers", took)
		}
		after(0)
		if ends := w.ends(); len(ends) != 2 || ends[0] != (settled{"a", nil}) || ends[1] != (settled{"b", nil}) {
			t.Errorf("OnSettled was called with %v", ends)
		}
		if w.logged("level=WARN") > 0 {
			t.Errorf("the log has a warning: %s", &w.log)
		}
	})
}

func TestEndingsOnTheStream(t *testing.T) {
	nack := func(n *workerv1.Nack) *workerv1.WorkerEvent {
		n.TaskId = "t"
		return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Nack{Nack: n}}
	}
	giveBack := func(d *workerv1.Defer) *workerv1.WorkerEvent {
		d.TaskId = "t"
		return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Defer{Defer: d}}
	}
	result := func(r *workerv1.Result) *workerv1.WorkerEvent {
		r.TaskId = "t"
		return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: r}}
	}
	for name, c := range map[string]struct {
		result Result
		want   *workerv1.WorkerEvent
	}{
		"completed":                  {Completed(map[string]any{"ok": true}), result(&workerv1.Result{Status: "COMPLETED", ResultJson: []byte(`{"ok":true}`)})},
		"completed without a result": {Completed(nil), result(&workerv1.Result{Status: "COMPLETED"})},
		"failed":                     {Failed("no such order"), result(&workerv1.Result{Status: "FAILED", Error: "no such order"})},
		"failed with a result": {
			FailedWith("no", struct{ Line int }{3}), result(&workerv1.Result{Status: "FAILED", Error: "no", ResultJson: []byte(`{"Line":3}`)}),
		},
		"cancelled":                   {Cancelled(), result(&workerv1.Result{Status: "CANCELLED"})},
		"nack":                        {Nack(30, "busy"), nack(&workerv1.Nack{DelaySeconds: 30, Reason: "busy"})},
		"nack with a negative delay":  {Nack(-1, ""), nack(&workerv1.Nack{})},
		"nack with backoff":           {NackWithBackoff("busy"), nack(&workerv1.Nack{Backoff: true, Reason: "busy"})},
		"defer":                       {Defer(30, "no room"), giveBack(&workerv1.Defer{DelaySeconds: 30, Reason: "no room"})},
		"defer with a negative delay": {Defer(-1, ""), giveBack(&workerv1.Defer{})},
		"abandon":                     {Abandon(), giveBack(&workerv1.Defer{})},
	} {
		told, err := c.result.outcome()
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := endingOnStream("t", told); !proto.Equal(got, c.want) {
			t.Errorf("%s: the worker says %v, want %v", name, got, c.want)
		}
	}
}

// Every field that a handler can read is filled, and says the same whichever way the task
// has come.
func TestATaskArrivesWhole(t *testing.T) {
	at := time.Date(2026, 12, 25, 10, 0, 0, 5, time.UTC)
	sent := &workerv1.Task{
		Id: "t-1", Command: "render", Payload: []byte(`{"page":1}`), Priority: 3, Webhook: "https://example.com/hook",
		Attempts: 2, MaxAttempts: 5, Deferrals: 1, MaxDeferrals: 7, TenantId: "tenant", LeaseUntil: timestamppb.New(time.Date(2026, 12, 25, 10, 1, 0, 0, time.UTC)),
		CreatedAt: timestamppb.New(at), ExpiresAt: timestamppb.New(at.Add(time.Hour)), Metadata: map[string]string{"owner": "billing"},
		TraceParent: "parent", TraceState: "state", ConcurrencyKey: "customer-7", ConcurrencyLimit: 2, MessageId: "order-1", Subscription: "print",
		DeadLetter: &workerv1.DeadLetter{SourceCommand: "draw", TaskId: "t-0", Attempts: 5, Error: "no disk", FailedAt: timestamppb.New(at), Path: []string{"order", "print"}},
	}
	// The second of two tasks has the text of its lease from the first.
	r := &run{handling: t.Context()}
	taken := r.takeOff([]*workerv1.Task{{LeaseUntil: sent.LeaseUntil}, sent})
	onStream := taken[1].task
	onStream.run, onStream.delivery = nil, 0
	for _, h := range taken {
		h.release()
	}
	deadline := at.Add(time.Hour)
	overHTTP := taskOf(&domain.Task{
		ID: "t-1", Command: "render", Payload: `{"page":1}`, Priority: 3, Webhook: "https://example.com/hook",
		Attempts: 2, MaxAttempts: 5, Deferrals: 1, MaxDeferrals: 7, TenantID: "tenant", LeaseUntil: "2026-12-25T10:01:00Z",
		CreatedAt: at, ExpiresAt: &deadline, Metadata: map[string]string{"owner": "billing"},
		TraceParent: "parent", TraceState: "state", ConcurrencyKey: "customer-7", ConcurrencyLimit: 2, MessageID: "order-1", Subscription: "print",
		DeadLetter: &domain.DeadLetter{SourceCommand: "draw", TaskID: "t-0", Attempts: 5, Error: "no disk", FailedAt: at, Path: []domain.Command{"order", "print"}},
	})
	if !reflect.DeepEqual(onStream, overHTTP) {
		t.Errorf("the stream brings\n%+v\nand HTTP\n%+v", onStream, overHTTP)
	}
	for _, v := range []reflect.Value{reflect.ValueOf(onStream), reflect.ValueOf(*onStream.DeadLetter)} {
		for i := range v.NumField() {
			if field := v.Type().Field(i); field.IsExported() && v.Field(i).IsZero() {
				t.Errorf("%s.%s is empty", v.Type().Name(), field.Name)
			}
		}
	}
	if bare := taskOnStream(&workerv1.Task{}); bare.DeadLetter != nil || bare.ExpiresAt != nil || !bare.CreatedAt.IsZero() {
		t.Errorf("a task without a history is %+v", bare)
	}
}

func TestTheLeaseOfADelivery(t *testing.T) {
	claimed := time.Date(2026, 12, 25, 10, 0, 0, 900_000_000, time.UTC)
	for what, c := range map[string]struct {
		claimed, until time.Time
		want           time.Duration
	}{
		"a server says both":           {claimed, claimed.Add(30 * time.Second), 30 * time.Second},
		"it does not say the claim":    {time.Time{}, claimed, defaultLease},
		"it does not say the end":      {claimed, time.Time{}, defaultLease},
		"the end comes before":         {claimed, claimed.Add(-time.Second), defaultLease},
		"the end is that of the claim": {claimed, claimed, defaultLease},
	} {
		if got := deliveryOf(Task{}, c.claimed, c.until).lease; got != c.want {
			t.Errorf("%s: the lease lasts %v, want %v", what, got, c.want)
		}
	}
}

// The clock of the server can be wrong by an hour. What counts is the time that the task
// had left when it was handed out.
func TestTheDeadlineOfADelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		there := now.Add(-time.Hour)
		deadline := there.Add(30 * time.Second)
		r := &run{handling: t.Context()}
		for what, c := range map[string]struct {
			task    Task
			claimed time.Time
			want    time.Time
		}{
			"a task without one":                     {Task{}, there, time.Time{}},
			"a task that was claimed at some time":   {Task{ExpiresAt: &deadline}, there, now.Add(30 * time.Second)},
			"a server that does not say when it was": {Task{ExpiresAt: &deadline}, time.Time{}, deadline},
		} {
			h := r.take([]delivery{deliveryOf(c.task, c.claimed, time.Time{})})[0]
			if h.release(); !h.deadline.Equal(c.want) {
				t.Errorf("%s: %v, want %v", what, h.deadline, c.want)
			}
		}
	})
}

// The slot of a Ready that was refused asks again after a pause, for as long as the
// server wants, and other slots get tasks meanwhile.
func TestAReadyThatIsRefused(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{Concurrency: 2}, done)
		s := st.node(1).open()
		s.ready(2)
		began := time.Now()
		limited := *domain.ErrRateLimited
		limited.RetryAfter = 20 * time.Second
		s.refuse(&limited)
		s.hand("a")
		_, readys := s.about("a")
		s.ready(1 - readys)
		if took := time.Since(began); took > time.Second {
			t.Errorf("the other slot waited for %v", took)
		}
		s.ready(1)
		if took := time.Since(began); took < 20*time.Second || took > 25*time.Second {
			t.Errorf("the slot asked again after %v, want 20 to 25 seconds", took)
		}
		if w.logged("no tasks can be claimed") != 1 || w.logged("code=rate_limited") != 1 {
			t.Errorf("the log does not have the refusal once: %s", &w.log)
		}
	})
}

// nodes is how many nodes a recorder has.
const nodes = 2

// recorder is a server that a random test plays. It has the rules of the real one for
// Readys and for tasks.
type recorder struct {
	*stage
	random *rand.Rand
	slots  int
	batch  int
	sides  []*party
	// strict says that no task comes after a Drain, which is the rule. A worker that goes
	// on bears it when a server breaks it, and one that stops may have returned by then.
	strict bool
	// held are the tasks that the server has handed out and that are not settled.
	held  map[string]bool
	given int
}

// party is a stream of a recorder.
type party struct {
	*side
	readys int
	// late is how many tasks the server had claimed for the stream when it gave up the
	// Readys. It hands them out all the same.
	late int
	// drained says that the node gives the stream no more tasks, closed that the worker
	// has closed its side, and gone that the stream has ended.
	drained, closed, gone bool
}

// giveUp gives up the Readys of the stream.
func (r *recorder) giveUp(p *party) {
	p.late += r.random.IntN(p.readys + 1)
	p.readys = 0
}

// hear takes in everything that the worker has to say.
func (r *recorder) hear() {
	for heard := true; heard; {
		heard = false
		synctest.Wait()
		for i := range nodes {
			select {
			case came := <-r.Node(i + 1).Came:
				s := came.As.(*side)
				s.welcome()
				r.sides = append(r.sides, &party{side: s})
				heard = true
			default:
			}
		}
		for _, p := range r.sides {
			for more := !p.gone && !p.closed; more; {
				select {
				case event, open := <-p.Got:
					heard = true
					if more = open; open {
						r.take(p, event)
						more = !p.gone
						continue
					}
					p.closed = true
					r.giveUp(p)
				default:
					more = false
				}
			}
		}
	}
	r.sides = slices.DeleteFunc(r.sides, func(p *party) bool { return p.gone })
}

// take answers a message.
func (r *recorder) take(p *party, event *workerv1.WorkerEvent) {
	switch {
	case event.GetReady() != nil:
		if p.drained {
			return
		}
		if p.readys++; p.readys > r.slots {
			r.t.Fatalf("the server holds %d Readys of a worker with %d slots", p.readys, r.slots)
		}
	case event.GetResultBatch() != nil:
		if r.random.IntN(40) == 0 { // the server takes no more than one at a time
			p.answer(event, domain.ErrInvalidRequest)
			return
		}
		// Each result of the batch is stored or refused by itself, as a single one is.
		acks := &workerv1.ResultAckBatch{}
		for _, result := range event.GetResultBatch().Results {
			if !r.held[result.TaskId] {
				acks.Acks = append(acks.Acks, &workerv1.ResultAck{TaskId: result.TaskId, Refusal: refusal(domain.ErrTaskNotInProgress)})
				continue
			}
			delete(r.held, result.TaskId)
			acks.Acks = append(acks.Acks, &workerv1.ResultAck{TaskId: result.TaskId, Ok: true})
		}
		if r.random.IntN(10) == 0 { // they are stored, and the answer lost
			r.end(p)
			return
		}
		p.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_ResultAckBatch{ResultAckBatch: acks}})
	case !r.held[subject(event)]:
		p.answer(event, domain.ErrTaskNotInProgress)
	default:
		delete(r.held, subject(event))
		if r.random.IntN(20) == 0 { // it is stored, and the answer lost
			r.end(p)
			return
		}
		p.answer(event, nil)
	}
}

func (r *recorder) end(p *party) {
	p.gone = true
	p.end(codes.Unavailable, nil)
}

// act lets one of the streams do something.
func (r *recorder) act() {
	p := r.sides[r.random.IntN(len(r.sides))]
	switch what := r.random.IntN(50); {
	case what == 0:
		r.end(p)
	case what < 3 && !p.drained:
		r.giveUp(p)
		for ; r.strict && p.late > 0 && !p.gone; p.late-- {
			r.handOut(p, 1)
		}
		p.drained = true
		p.drain("", time.Duration(r.random.IntN(60))*time.Second)
	case p.late > 0:
		p.late--
		r.handOut(p, 1)
	case p.closed:
		p.gone = true
		p.end(codes.OK, nil)
	case p.readys == 0:
	case what < 9:
		p.readys--
		p.refuse([]*domain.Error{domain.ErrLeaderUnavailable, domain.ErrInternal, domain.ErrOutcomeUnknown, domain.ErrRateLimited}[r.random.IntN(4)])
	default:
		p.readys--
		r.handOut(p, 1+r.random.IntN(r.batch))
	}
}

// handOut gives the worker tasks, unless the stream has ended: a server takes back what it
// cannot deliver.
func (r *recorder) handOut(p *party, tasks int) {
	if p.Ended() {
		p.gone = true
		return
	}
	ids := make([]string, tasks)
	for i := range ids {
		r.given++
		ids[i] = fmt.Sprint("t-", r.given)
		r.held[ids[i]] = true
	}
	p.hand(ids...)
	synctest.Wait()
}

// outcomes is a handler whose time and result depend on the ID of the task. Half of the
// tasks take no time, so that their results travel together, some take less than a result
// waits for the next one, and the others much longer. Now and then it ends its goroutine,
// or panics.
func outcomes(_ context.Context, task Task) Result {
	n := len(task.ID) + int(task.ID[len(task.ID)-1])
	var k int
	_, _ = fmt.Sscanf(task.ID, "t-%d", &k)
	switch k % 6 {
	case 0, 1, 2:
	case 3:
		time.Sleep(time.Duration(k%5) * 400 * time.Microsecond)
	default:
		time.Sleep(time.Duration(n%7) * 300 * time.Millisecond)
	}
	switch k % 17 {
	case 4:
		runtime.Goexit()
	case 9:
		panic("boom")
	}
	return []Result{Completed(map[string]any{"ok": true}), Failed("broken"), Nack(1, "busy"), Defer(1, "no room"), NackWithBackoff("later")}[n%5]
}

func playedBy(st *stage, slots int, seed uint64) (*recorder, *worker) {
	random := rand.New(rand.NewPCG(seed, 860))
	r := &recorder{stage: st, random: random, slots: slots, batch: 1 + random.IntN(6), held: map[string]bool{}}
	return r, st.run(Config{Concurrency: slots, BatchSize: r.batch}, outcomes)
}

// play lets the server do several things at a time, now and then.
func (r *recorder) play(turns int) {
	for range turns {
		time.Sleep(time.Duration(r.random.IntN(800)) * time.Millisecond)
		for range 1 + r.random.IntN(8) {
			if r.hear(); len(r.sides) > 0 {
				r.act()
			}
		}
	}
}

// TestNoReadyAndNoTaskIsLost plays a server that does all that a server can, at random:
// it hands out tasks one by one and in batches, refuses Readys, ends streams, drains
// them, and loses its answers, those to several results at once too. It refuses the
// results of tasks that it does not hold, each by itself, and now and then every message
// with more than one. It never holds more Readys than the worker has slots, and
// when the failures are over it holds one for each slot. Every task that it has handed
// out was settled or given back.
//
// It goes on until a task has come that no place waited for, which is the case that is
// easy to get wrong. That happens in one game of four or so, and now and then in none of 30.
func TestNoReadyAndNoTaskIsLost(t *testing.T) {
	const slots = 4
	noPlace := 0
	for seed := uint64(0); seed < 100 || noPlace == 0 && seed < 300; seed++ {
		onStage(t, nodes, func(st *stage) {
			r, w := playedBy(st, slots, seed)
			r.play(200)
			for _, p := range r.sides {
				p.late = 0
			}
			for range 60 {
				time.Sleep(time.Second)
				r.hear()
			}
			open := 0
			for _, p := range r.sides {
				open += p.readys
			}
			if open != slots {
				t.Errorf("seed %d: the server holds %d Readys in the end, want one for each of the %d slots", seed, open, slots)
			}
			handled := len(w.ends())
			if noPlace += r.given - handled; len(r.held) > 0 || handled < r.given/2 {
				t.Errorf("seed %d: %d of %d tasks were handled, and nobody has settled %v", seed, handled, r.given, r.held)
			}
		})
	}
	if noPlace == 0 {
		t.Error("no task has come without a place for it, so the test is not worth much")
	}
}

// TestNoTaskIsLostAtTheStop does the same while the worker stops: when Run has returned,
// the server holds no task of it.
func TestNoTaskIsLostAtTheStop(t *testing.T) {
	late := 0
	for seed := range uint64(300) {
		onStage(t, nodes, func(st *stage) {
			r, w := playedBy(st, 4, seed)
			r.strict = true
			r.play(2 + r.random.IntN(8))
			w.cancel()
			given := r.given
			for began := time.Now(); !isClosed(w.over); {
				if r.play(1); time.Since(began) > 20*time.Second {
					t.Fatalf("seed %d: Run goes on", seed)
				}
			}
			late += r.given - given
			if r.hear(); len(r.held) > 0 {
				t.Errorf("seed %d: nobody has settled %v of %d tasks", seed, r.held, r.given)
			}
		})
	}
	if late == 0 {
		t.Error("no task has come while the worker stopped, so the test is not worth much")
	}
}

// Results that wait for the writer at the same moment go out together, after everything
// else. A server bounds how many can come together, and how much.
func TestTogether(t *testing.T) {
	result := func(id string, bytes int) *message {
		return &message{Body: &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: id, ResultJson: make([]byte, bytes)}}}}
	}
	ready := &message{Body: &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{}}}}
	many := make([]*message, maxInBatch+2)
	for i := range many {
		many[i] = result(fmt.Sprint("m", i), 1)
	}
	for name, c := range map[string]struct {
		messages []*message
		alone    bool
		want     []int // how many results each message has; 0 is a Ready
	}{
		"nothing":                {nil, false, nil},
		"one result":             {[]*message{result("a", 1)}, false, []int{1}},
		"two around a Ready":     {[]*message{result("a", 1), ready, result("b", 1)}, false, []int{0, 2}},
		"too many":               {many, false, []int{maxInBatch, 2}},
		"too much":               {[]*message{result("a", maxBatchBytes-1), result("b", 1), result("c", 1)}, false, []int{2, 1}},
		"one that is too much":   {[]*message{result("a", 1), result("b", 2*maxBatchBytes), result("c", 1)}, false, []int{1, 1, 1}},
		"a server that wants no": {[]*message{result("a", 1), ready, result("b", 1)}, true, []int{1, 0, 1}},
	} {
		var got []int
		for _, event := range together(c.messages, c.alone, nil) {
			switch {
			case event.GetReady() != nil:
				got = append(got, 0)
			case event.GetResult() != nil:
				got = append(got, 1)
			default:
				got = append(got, len(event.GetResultBatch().GetResults()))
			}
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: the messages have %v results, want %v", name, got, c.want)
		}
	}
}

// A server that refuses several results in one message gets them one by one, now and
// later.
func TestABatchThatTheServerRefuses(t *testing.T) {
	const slots = 8
	for _, why := range []*domain.Error{domain.ErrInvalidRequest, domain.ErrPayloadTooLarge} {
		onStage(t, 1, func(st *stage) {
			body := map[string]string{"text": strings.Repeat("x", 40<<10)}
			w := st.run(Config{Concurrency: slots}, takes(time.Second, Completed(body)))
			s := st.node(1).open()
			var batches [2]int // of each round
			readys := 0
			for round := range batches {
				s.ready(slots - readys)
				readys = 0
				for i := range slots {
					s.hand(fmt.Sprint("t-", round, i))
				}
				synctest.Wait()
				goOn := s.Hold()
				after(2 * time.Second)
				goOn() // the results of the round have waited for each other
				for ended := 0; ended < slots; {
					switch event := s.Next(); {
					case event.GetReady() != nil:
						readys++
					case event.GetResultBatch() != nil:
						batches[round]++
						s.answer(event, why)
					default:
						ended++
						s.answer(event, nil)
					}
				}
			}
			if batches[0] == 0 || batches[1] > 0 {
				t.Errorf("%s: %v messages had several results, want some before the refusal and none after it", why.Code, batches)
			}
			after(0)
			for _, end := range w.ends() {
				if end.err != nil {
					t.Errorf("OnSettled was told %v for %s", end.err, end.id)
				}
			}
		})
	}
}

// A message that the server would not take ends the stream, so the client does not send
// it. The task fails with a reason, as over HTTP.
func TestAResultThatIsTooLargeForTheStream(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{}, func(context.Context, Task) Result {
			return Completed(map[string]string{"text": strings.Repeat("x", 1<<20)})
		})
		s := st.node(1).open()
		s.ready(1)
		s.hand("a")
		event, _ := s.about("a")
		if got := event.GetResult(); got.GetStatus() != "FAILED" || !strings.Contains(got.GetError(), "1048576") {
			t.Errorf("the worker said %v, want a failure that names the limit", got)
		}
		if after(0); !errors.Is(w.onlyEnd(t), domain.ErrPayloadTooLarge) {
			t.Errorf("OnSettled was told %v", w.onlyEnd(t))
		}
	})
}

func TestACancelOnTheStream(t *testing.T) {
	for name, tell := range map[string]func(*side){
		"at once": func(s *side) {
			s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_TaskCancel{TaskCancel: &workerv1.TaskCancel{TaskId: "b", Reason: "withdrawn"}}})
		},
		"with a heartbeat": func(s *side) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.cancelled["b"] = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			onStage(t, 1, func(st *stage) {
				var cause error
				st.run(Config{Concurrency: 2}, obeys(30*time.Second, Cancelled(), &cause))
				s := st.node(1).open()
				s.ready(2)
				s.hand("a")
				s.hand("b")
				synctest.Wait()
				tell(s)
				began := time.Now()
				event, _ := s.about("b")
				if event.GetResult().GetStatus() != "CANCELLED" || !errors.Is(cause, ErrCancelRequested) || time.Since(began) > 20*time.Second {
					t.Errorf("after %v the worker said %v, and the cause was %v", time.Since(began), event, cause)
				}
				if name == "at once" && !strings.HasSuffix(cause.Error(), ": withdrawn") {
					t.Errorf("the cause %q does not have the reason", cause)
				}
				if event, _ = s.about("a"); event.GetResult().GetStatus() != "COMPLETED" {
					t.Errorf("the other task ended with %v", event)
				}
			})
		})
	}
}

// Each handler of a batch gets the context of its own task, also when the cancel came
// before its turn. Then it does not begin.
func TestACancelInABatch(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		var ran []string
		st.run(Config{BatchSize: 3}, func(ctx context.Context, task Task) Result {
			ran = append(ran, task.ID)
			time.Sleep(time.Second)
			if ctx.Err() != nil {
				t.Errorf("the context of %s has ended: %v", task.ID, context.Cause(ctx))
			}
			return Completed(nil)
		})
		s := st.node(1).open()
		s.ready(1)
		s.hand("a", "b", "c")
		s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_TaskCancel{TaskCancel: &workerv1.TaskCancel{TaskId: "b"}}})
		if got, want := s.endings(3), map[string]string{"a": "COMPLETED", "b": "CANCELLED", "c": "COMPLETED"}; !maps.Equal(got, want) {
			t.Errorf("the tasks ended as %v, want %v", got, want)
		}
		if want := []string{"a", "c"}; !reflect.DeepEqual(ran, want) {
			t.Errorf("the handlers ran for %v, want %v", ran, want)
		}
	})
}

// A report of progress waits for the server, but no longer than its caller wants. That the
// caller has given up does not harm the next one.
func TestProgressOnTheStream(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		n := st.node(1)
		var errs []error
		w := st.run(Config{}, func(ctx context.Context, task Task) Result {
			report := func(value int, within time.Duration) {
				ctx, cancel := context.WithTimeout(ctx, within)
				defer cancel()
				errs = append(errs, task.ReportProgress(ctx, value))
			}
			report(1, time.Hour)
			report(2, time.Hour)
			report(3, time.Second)
			report(4, time.Hour)
			n.Stop()
			report(5, time.Second)
			n.Start()
			return Completed(nil)
		})
		s := n.open()
		s.ready(1)
		s.hand("a")
		s.about("a")
		second, _ := s.told("a")
		s.answer(second, domain.ErrPayloadTooLarge)
		third, _ := s.told("a")
		fourth, _ := s.told("a")
		s.answer(third, nil)
		s.answer(fourth, nil)
		n.open().about("a")
		if after(0); w.onlyEnd(t) != nil || len(errs) != 5 {
			t.Fatalf("OnSettled was told %v after the reports %v", w.onlyEnd(t), errs)
		}
		if errs[0] != nil || !errors.Is(errs[1], domain.ErrPayloadTooLarge) || errs[3] != nil {
			t.Errorf("the reports that the server has answered returned %v", errs)
		}
		if !errors.Is(errs[2], context.DeadlineExceeded) || !errors.Is(errs[2], domain.ErrOutcomeUnknown) {
			t.Errorf("a report without an answer returned %v", errs[2])
		}
		if !errors.Is(errs[4], context.DeadlineExceeded) || errors.Is(errs[4], domain.ErrOutcomeUnknown) {
			t.Errorf("a report without a server returned %v", errs[4])
		}
		if got := string(fourth.GetProgress().GetValue()); got != "4" {
			t.Errorf("the progress is %s", got)
		}
	})
}

// The refusal of a result reaches the program and the log.
func TestARefusedResultOnTheStream(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{}, done)
		s := st.node(1).open()
		s.ready(1)
		s.hand("a")
		event, _ := s.told("a")
		s.answer(event, domain.ErrForbidden)
		if after(0); !errors.Is(w.onlyEnd(t), domain.ErrForbidden) {
			t.Errorf("OnSettled was told %v", w.onlyEnd(t))
		}
		if w.logged("taskId=a command=WORK err=\"forbidden") != 1 {
			t.Errorf("the log does not have the refusal: %s", &w.log)
		}
	})
}

// A later server can say things that this client does not know.
func TestWhatTheServerSaysBesides(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{}, done)
		s := st.node(1).open()
		s.ready(1)
		s.Send(&workerv1.ServerEvent{})
		s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_Error{Error: &workerv1.ServerError{Refusal: refusal(domain.ErrInvalidRequest)}}})
		s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_ResultAck{ResultAck: &workerv1.ResultAck{TaskId: "unknown", Ok: true}}})
		s.Quiet(time.Minute) // none of them has answered the Ready
		s.hand("a")
		s.about("a")
		if w.logged("unknown event") != 1 || w.logged("level=WARN") != 1 || w.logged("code=\"\"") > 0 {
			t.Errorf("the log has %s", &w.log)
		}
	})
}
