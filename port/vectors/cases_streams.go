//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"math"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

func message(m proto.Message) []byte {
	return must(proto.MarshalOptions{Deterministic: true}.Marshal(m))
}

// said asks an operation about a stream that begins with a hello.
func said(op, claims, token string, events ...proto.Message) question {
	var hello proto.Message = &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}}
	if op == "grpc.worker" {
		hello = &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token, WorkerId: "w7"}}}
	}
	in := []any{claims, message(hello)}
	for _, event := range events {
		in = append(in, message(event))
	}
	return ask(op, in...)
}

// #nosec G101 -- the claims of a token that nobody signed
const workerToken = `{"sub":"w1","tid":"acme","eventTypes":["render"],"scope":"codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result"}`

func streamCases() []question {
	var questions []question
	for _, op := range []string{"grpc.producer", "grpc.worker"} {
		for _, claims := range []string{tenantToken, adminToken, workerToken, reserved, publishClaims, `{"sub":"Acme"}`, `{"tid":"acme"}`, `{"sub":"w1","tid":"acme","scope":"codeq:topics:manage"}`, `{"sub":"w1","tid":"acme","eventTypes":["*"]}`, `{"sub":"a b","tid":"acme","eventTypes":["*"],"scope":"codeq:claim"}`} {
			questions = append(questions, said(op, claims, "good"))
		}
		questions = append(questions, said(op, workerToken, "refused"), said(op, workerToken, "unchecked"), said(op, workerToken, ""), said(op, workerToken, " \t"), ask(op, workerToken), ask(op, workerToken, ""))
	}
	for _, name := range []string{"", "w 1", "W-1", "é", repeated(128), repeated(129), repeated(256), repeated(257)} {
		questions = append(questions, ask("grpc.worker", workerToken, message(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: "good", WorkerId: name}}})))
	}
	return concat(questions, producerCases(), workerCases())
}

func creating(change func(*producerv1.CreateTask)) *producerv1.ProducerEvent {
	return &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: created(change)}}
}

func created(change func(*producerv1.CreateTask)) *producerv1.CreateTask {
	create := &producerv1.CreateTask{Seq: 7, Command: someCommand, Payload: []byte(`{"n":1}`)}
	change(create)
	return create
}

// times of a message, which can hold one that no record can.
func protoTimes() []*timestamppb.Timestamp {
	return []*timestamppb.Timestamp{timestamppb.New(noon), {}, {Seconds: 32472144000}, {Seconds: 253402300799, Nanos: 999999999}, {Seconds: 253402300800}, {Seconds: -62135596800}, {Seconds: -62135596801}, {Seconds: 1, Nanos: -1}, {Seconds: 1, Nanos: 1000000000}, {Seconds: math.MaxInt64}}
}

func producerCases() []question {
	changes := []func(*producerv1.CreateTask){
		func(*producerv1.CreateTask) {}, func(c *producerv1.CreateTask) { c.Command = "a b" }, func(c *producerv1.CreateTask) { c.Command = "" }, func(c *producerv1.CreateTask) { c.Command = "cf-build" }, func(c *producerv1.CreateTask) { c.Command = " render " },
		func(c *producerv1.CreateTask) { c.Payload = nil }, func(c *producerv1.CreateTask) { c.Payload = []byte("x") }, func(c *producerv1.CreateTask) { c.Payload = []byte(` {"b": 1.0, "a": "<b>" } `) }, func(c *producerv1.CreateTask) { c.Payload = []byte("null") }, func(c *producerv1.CreateTask) { c.Payload = []byte("\"\xff\"") }, func(c *producerv1.CreateTask) { c.Payload = []byte(" ") },
		func(c *producerv1.CreateTask) { c.Priority, c.MaxAttempts, c.MaxDeferrals = -5, -1, math.MaxInt32 }, func(c *producerv1.CreateTask) { c.DelaySeconds = -1 }, func(c *producerv1.CreateTask) { c.DelaySeconds = 60 }, func(c *producerv1.CreateTask) { c.Webhook = "https://hooks.example" }, func(c *producerv1.CreateTask) { c.TaskId, c.DeduplicationKey = "t-1", "d" },
		func(c *producerv1.CreateTask) { c.IdempotencyKey = "k" }, func(c *producerv1.CreateTask) { c.IdempotencyKey = "a\nb" }, func(c *producerv1.CreateTask) { c.IdempotencyKey = repeated(257) }, func(c *producerv1.CreateTask) { c.Metadata = map[string]string{"z": "1", "a": "2"} }, func(c *producerv1.CreateTask) { c.ConcurrencyKey, c.ConcurrencyLimit = "c", 2 },
		func(c *producerv1.CreateTask) {
			c.TraceParent, c.TraceState = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01", "k=v"
		}, func(c *producerv1.CreateTask) { c.TraceParent = "x" },
	}
	for _, at := range protoTimes() {
		changes = append(changes, func(c *producerv1.CreateTask) { c.RunAt = at }, func(c *producerv1.CreateTask) { c.ExpiresAt = at })
	}
	var questions []question
	for _, change := range changes {
		questions = append(questions, said("grpc.producer", tenantToken, "good", creating(change)))
	}
	batch := func(items ...*producerv1.CreateTask) *producerv1.ProducerEvent {
		return &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_CreateBatch{CreateBatch: &producerv1.CreateTaskBatch{Tasks: items}}}
	}
	plain := created(changes[0])
	questions = append(questions, said("grpc.producer", reserved, "good", creating(changes[3])), said("grpc.producer", tenantToken, "good", batch()), said("grpc.producer", tenantToken, "good", batch(plain)), said("grpc.producer", tenantToken, "good", batch(plain, created(changes[1]), created(changes[3]), plain)), said("grpc.producer", tenantToken, "good", batch(created(changes[1]), plain, created(changes[3]))))
	for _, token := range []string{tenantToken, adminToken, strangers, `{"sub":"w1","tid":"acme","scope":"codeq:tasks:cancel"}`} {
		for _, reason := range []string{"", "not <needed>", repeated(2000)} {
			questions = append(questions, said("grpc.producer", token, "good", &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Cancel{Cancel: &producerv1.CancelTask{TaskId: "t1", Reason: reason}}}))
		}
	}
	return append(questions, publishCases()...)
}

func publishCases() []question {
	changes := []func(*producerv1.Publish){
		func(*producerv1.Publish) {}, func(p *producerv1.Publish) { p.Topic = "" }, func(p *producerv1.Publish) { p.Topic = "cf-build" }, func(p *producerv1.Publish) { p.Payload = nil }, func(p *producerv1.Publish) { p.Payload = []byte("x") }, func(p *producerv1.Publish) { p.Payload = []byte("\"\xff\"") }, func(p *producerv1.Publish) { p.MessageId = "a b" }, func(p *producerv1.Publish) { p.DelaySeconds = -1 }, func(p *producerv1.Publish) { p.RunAt = timestamppb.New(noon.Add(time.Hour)) },
		func(p *producerv1.Publish) {
			p.Priority, p.Webhook, p.Metadata, p.MaxAttempts, p.MaxDeferrals, p.ConcurrencyKey, p.ConcurrencyLimit = 3, "https://x", map[string]string{"a": "b"}, 2, 1, "c", 1
		},
	}
	var questions []question
	for _, change := range changes {
		publish := &producerv1.Publish{Seq: 9, Topic: "orders", Payload: []byte(`{"n":1}`)}
		change(publish)
		questions = append(questions, said("grpc.producer", tenantToken, "good", &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Publish{Publish: publish}}))
	}
	return questions
}

func workerCases() []question {
	yes, no := true, false
	events := []*workerv1.WorkerEvent{
		{}, {Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: "good"}}}, {Event: &workerv1.WorkerEvent_Heartbeat{Heartbeat: &workerv1.Heartbeat{TaskId: "t1", ExtendSeconds: 30}}}, {Event: &workerv1.WorkerEvent_Heartbeat{Heartbeat: &workerv1.Heartbeat{TaskId: "t1", ExtendSeconds: -1}}}, {Event: &workerv1.WorkerEvent_Abandon{Abandon: &workerv1.Abandon{TaskId: "t1"}}},
	}
	for _, ready := range []*workerv1.Ready{{}, {Commands: []string{"render"}, LeaseSeconds: 30}, {Commands: []string{"parse"}}, {Commands: []string{"Render", " render ", ""}}, {Commands: []string{"render"}, LeaseSeconds: -1}, {Count: 2}, {Count: 3}, {Count: 4}, {Count: -1}, {Count: 1}} {
		events = append(events, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: ready}})
	}
	for _, value := range []string{"", "null", `{"percent":50}`, "x", ` { "b" : 1.0 , "a" : "<b>" } `, `"` + repeated(4095) + `"`} {
		events = append(events, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Progress{Progress: &workerv1.Progress{TaskId: "t1", Value: []byte(value)}}})
	}
	for _, nack := range []*workerv1.Nack{{TaskId: "t1"}, {TaskId: "t1", DelaySeconds: 5, Reason: "later"}, {TaskId: "t1", DelaySeconds: -5}, {TaskId: "t1", Retryable: &no}, {TaskId: "t1", Retryable: &yes, Backoff: true}, {TaskId: "t1", Retryable: &no, Backoff: true}, {TaskId: "t1", Backoff: true, DelaySeconds: 5}} {
		events = append(events, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Nack{Nack: nack}})
	}
	for _, back := range []*workerv1.Defer{{TaskId: "t1"}, {TaskId: "t1", DelaySeconds: 5, Reason: "later"}, {TaskId: "t1", DelaySeconds: -5}} {
		events = append(events, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Defer{Defer: back}})
	}
	results := []*workerv1.Result{{TaskId: "t1", Status: "COMPLETED", ResultJson: []byte(`{"b":1.0,"a":"<b>"}`)}, {TaskId: "t1", Status: "COMPLETED"}, {TaskId: "t1", Status: "COMPLETED", ResultJson: []byte("x")}, {TaskId: "t1", Status: "COMPLETED", ResultJson: []byte("{\"a\":\"\xff\"}")}, {TaskId: "t1", Status: "COMPLETED", ResultJson: []byte("null")}, {TaskId: "t1", Status: "COMPLETED", ResultJson: []byte("[]")}, {TaskId: "t1", Status: "FAILED", Error: "boom"}, {TaskId: "t1", Status: "FAILED"}, {TaskId: "t1", Status: "completed"}, {TaskId: "t1"}, {Status: "COMPLETED", ResultJson: []byte("{}")}}
	for _, result := range results {
		events = append(events, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: result}})
	}
	for _, batch := range [][]*workerv1.Result{{}, results[:1], results[:3], results[1:4], results[:4]} {
		events = append(events, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_ResultBatch{ResultBatch: &workerv1.ResultBatch{Results: batch}}})
	}
	var questions []question
	for _, event := range events {
		questions = append(questions, said("grpc.worker", workerToken, "good", event))
	}
	// #nosec G101 -- the claims of a token that nobody signed
	const everything = `{"sub":"w1","tid":"acme","eventTypes":["*"],"scope":"codeq:claim"}`
	questions = append(questions, said("grpc.worker", everything, "good", &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{"bytes"}}}}))
	for _, event := range []*workerv1.WorkerEvent{events[2], events[4], events[6]} {
		questions = append(questions, said("grpc.worker", `{"sub":"w1","tid":"acme","eventTypes":["*"],"scope":"codeq:nack"}`, "good", event), said("grpc.worker", adminToken, "good", event))
	}
	return questions
}
