// Package grpc_test holds the streams to the HTTP API: a producer and a worker can
// do on their streams what they can do with requests.
package grpc_test

import (
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// events has, for every operation of a producer or a worker, the message that asks
// for the same on its stream.
var events = map[string]proto.Message{
	"createTask":     &producerv1.CreateTask{},
	"createTasks":    &producerv1.CreateTaskBatch{},
	"cancelTask":     &producerv1.CancelTask{},
	"publishMessage": &producerv1.Publish{},

	"claimTask":      &workerv1.Ready{},
	"claimTasks":     &workerv1.Ready{},
	"submitResult":   &workerv1.Result{},
	"submitResults":  &workerv1.ResultBatch{},
	"heartbeatTask":  &workerv1.Heartbeat{},
	"reportProgress": &workerv1.Progress{},
	"nackTask":       &workerv1.Nack{},
	"deferTask":      &workerv1.Defer{},
	"abandonTask":    &workerv1.Abandon{},
}

// onlyOverHTTP says why the other operations have no message.
var onlyOverHTTP = map[string]string{
	"getTask":       "a stream does not read what the server has",
	"getTaskResult": "a stream does not read what the server has",
	"deleteTask":    "it is for administrators",
	"requeueTask":   "it is for administrators",
	"cleanupTasks":  "it is for administrators",

	"listTopicSubscriptions":  "it is for administrators",
	"getTopicSubscription":    "it is for administrators",
	"putTopicSubscription":    "it is for administrators",
	"deleteTopicSubscription": "it is for administrators",
}

func TestEveryOperationOfAProducerOrAWorkerIsOnAStream(t *testing.T) {
	t.Parallel()
	known := map[string]bool{}
	for _, operation := range openapi.API(t).Operations {
		if !slices.ContainsFunc(operation.Tags, func(tag string) bool {
			return slices.Contains([]string{"tasks", "messages", "results", "workers"}, tag)
		}) {
			continue
		}
		known[operation.ID] = true
		event, excused := events[operation.ID], onlyOverHTTP[operation.ID] != ""
		switch {
		case event == nil && !excused:
			t.Errorf("%s has no message on a stream; add one, or say here why it has none", operation.ID)
		case event != nil && excused:
			t.Errorf("%s has a message and an excuse for having none", operation.ID)
		case event != nil && !sent(event):
			t.Errorf("%s: no stream takes a %s", operation.ID, event.ProtoReflect().Descriptor().FullName())
		}
	}
	for id := range events {
		if !known[id] {
			t.Errorf("the HTTP API has no operation %s", id)
		}
	}
	for id := range onlyOverHTTP {
		if !known[id] {
			t.Errorf("the HTTP API has no operation %s that needs an excuse", id)
		}
	}
}

// sent reports whether a client can send message, by itself or inside another.
func sent(message proto.Message) bool {
	var events protoreflect.FieldDescriptors
	switch message.(type) {
	case *producerv1.CreateTask, *producerv1.CreateTaskBatch, *producerv1.CancelTask, *producerv1.Publish:
		events = (&producerv1.ProducerEvent{}).ProtoReflect().Descriptor().Fields()
	default:
		events = (&workerv1.WorkerEvent{}).ProtoReflect().Descriptor().Fields()
	}
	for i := range events.Len() {
		if events.Get(i).Message() == message.ProtoReflect().Descriptor() {
			return true
		}
	}
	return false
}

func TestTheMessagesHaveTheFieldsOfTheHTTPAPI(t *testing.T) {
	t.Parallel()
	const (
		neverYet = "a task that was just claimed has none"
		internal = "it is for the server itself"
		waits    = "the server holds a Ready until there is a task"
	)
	for _, pair := range []struct {
		schema  string
		message proto.Message
		renamed map[string]string // what the message calls a field, in the spelling of JSON
		without map[string]string // why the message has no such field
	}{
		{schema: "CreateTasksItem", message: &producerv1.CreateTask{}},
		{schema: "CancelTask", message: &producerv1.CancelTask{}},
		{schema: "PublishMessage", message: &producerv1.Publish{}},
		{schema: "PublishedMessage", message: &producerv1.PublishAck{}, without: map[string]string{
			"tasks": "the ack counts them",
		}},
		{schema: "Task", message: &workerv1.Task{}, without: map[string]string{
			"error": neverYet, "finishedAt": neverYet, "cancelRequestedAt": neverYet, "cancelReason": neverYet,
			"lastKnownLocation": internal, "resultKey": internal,
			"attemptLog": "the answer to a claim leaves it out too",
			"recipients": "the answer to a claim leaves it out too",
		}},
		{schema: "DeadLetter", message: &workerv1.DeadLetter{}},
		{schema: "ClaimTask", message: &workerv1.Ready{}, without: map[string]string{"waitSeconds": waits}},
		{schema: "ClaimTasks", message: &workerv1.Ready{}, without: map[string]string{"waitSeconds": waits}},
		{schema: "SubmitResult", message: &workerv1.Result{}, renamed: map[string]string{"result": "resultJson"}, without: map[string]string{
			"artifacts": "a worker that has some submits its result over HTTP",
			"workerId":  "the HTTP API ignores it",
		}},
		{schema: "Heartbeat", message: &workerv1.Heartbeat{}},
		{schema: "LeaseExtended", message: &workerv1.HeartbeatAck{}},
		{schema: "ReportProgress", message: &workerv1.Progress{}, renamed: map[string]string{"progress": "value"}},
		{schema: "LeaseKept", message: &workerv1.ProgressAck{}},
		{schema: "Nack", message: &workerv1.Nack{}},
		{schema: "Nacked", message: &workerv1.NackAck{}, renamed: map[string]string{"delaySeconds": "appliedDelaySeconds"}},
		{schema: "Defer", message: &workerv1.Defer{}},
		{schema: "Deferred", message: &workerv1.DeferAck{}, renamed: map[string]string{"delaySeconds": "appliedDelaySeconds"}},
		{schema: "Abandoned", message: &workerv1.AbandonAck{}},
	} {
		schema := openapi.API(t).Schemas[pair.schema]
		if schema == nil {
			t.Errorf("the HTTP API has no schema %s", pair.schema)
			continue
		}
		fields, message := openapi.Fields(schema), pair.message.ProtoReflect().Descriptor()
		for name := range fields {
			as := name
			if renamed := pair.renamed[name]; renamed != "" {
				as = renamed
			}
			has, excused := message.Fields().ByJSONName(as) != nil, pair.without[name] != ""
			if has == excused {
				t.Errorf("%s.%s: %s has a field %s: %t; with an excuse for having none: %t", pair.schema, name, message.FullName(), as, has, excused)
			}
		}
		for name := range pair.without {
			if _, known := fields[name]; !known {
				t.Errorf("%s has no field %s that needs an excuse", pair.schema, name)
			}
		}
	}
}

// TestEveryAckSaysWhy: whoever gets an ack finds in the same two fields whether the
// message was refused, and why.
func TestEveryAckSaysWhy(t *testing.T) {
	t.Parallel()
	acks := 0
	for _, file := range []protoreflect.FileDescriptor{producerv1.File_codeq_producer_v1_producer_proto, workerv1.File_codeq_worker_v1_worker_proto} {
		for i := range file.Messages().Len() {
			message := file.Messages().Get(i)
			if !strings.HasSuffix(string(message.Name()), "Ack") || message.Name() == "HelloAck" {
				continue
			}
			acks++
			ok, refusal := message.Fields().ByNumber(2), message.Fields().ByNumber(15)
			if ok == nil || ok.Name() != "ok" || ok.Kind() != protoreflect.BoolKind {
				t.Errorf("%s does not say in field 2 whether all went well", message.FullName())
			}
			if refusal == nil || refusal.Message() != file.Messages().ByName("Refusal") {
				t.Errorf("%s has no Refusal in field 15", message.FullName())
			}
		}
	}
	if acks == 0 {
		t.Error("there are no acks")
	}
}
