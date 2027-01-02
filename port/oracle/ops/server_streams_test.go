package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// TestARealServerStreamsTheSame sends the events of the vectors to the gRPC ports of a node.
func TestARealServerStreamsTheSame(t *testing.T) {
	real := realServer(t)
	connect := func(address string) *grpc.ClientConn {
		conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	producers := producerv1.NewProducerStreamClient(connect(real.Config.ProducerStreamAddr))
	workers := workerv1.NewWorkerStreamClient(connect(real.Config.WorkerStreamAddr))
	for _, v := range stored(t)["streams"] {
		in := make(Args, len(v.In))
		for i := range v.In {
			in[i] = v.In[i]
		}
		tokens := tokenOf{in.claims(0)}
		// A task for the worker to claim is there when it asks for one.
		lacks := "/tasks"
		if v.Op == "grpc.worker" && strings.Contains(string(v.Out[0]), `"call":"Await`) {
			lacks = "/claim"
		}
		real.prepare("POST", lacks)
		real.changed = true
		if strings.Contains(string(v.Out[0]), theQueueOfBytes) {
			real.createBytes(producers)
		}
		real.producer.now, real.worker.now = tokens, tokens
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		var got, want Answer
		if v.Op == "grpc.producer" {
			stream, err := producers.Stream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got, want = converse[producerv1.ProducerEvent, producerv1.ServerEvent](in, stream), v.answer()
			sameStream[producerv1.ServerEvent](t, v, got, want)
		} else {
			stream, err := workers.Stream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got, want = converse[workerv1.WorkerEvent, workerv1.ServerEvent](in, stream), v.answer()
			sameStream[workerv1.ServerEvent](t, v, got, want)
		}
		cancel()
	}
}

// createBytes creates the task whose payload is no UTF-8.
func (n *node) createBytes(producers producerv1.ProducerStreamClient) {
	n.t.Helper()
	claims := tokenOf{Args{[]byte(rootClaims)}.claims(0)}
	n.producer.now = claims
	stream, err := producers.Stream(n.t.Context())
	if err != nil {
		n.t.Fatal(err)
	}
	for _, event := range []*producerv1.ProducerEvent{
		{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: "t"}}},
		{Event: &producerv1.ProducerEvent_Create{Create: &producerv1.CreateTask{Command: theQueueOfBytes, Payload: []byte("\"\xff\""), TaskId: taskOfBytes, Priority: 5, MaxAttempts: 3}}},
	} {
		if err := stream.Send(event); err != nil {
			n.t.Fatal(err)
		}
		if answer, err := stream.Recv(); err != nil || answer.GetCreateAck().GetRefusal() != nil {
			n.t.Fatalf("%v: %v", err, answer)
		}
	}
	if err := stream.CloseSend(); err != nil {
		n.t.Fatal(err)
	}
}

// answer is that of a vector, in the form of the one that an operation gives.
func (v vector) answer() Answer {
	a := Answer{}
	for _, field := range v.Out {
		a.Fields = append(a.Fields, field)
	}
	return a
}

// converse sends the events of a question and waits for an answer to each.
func converse[In, Out any, M interface {
	*In
	proto.Message
}](in Args, stream grpc.BidiStreamingClient[In, Out],
) Answer {
	t := newTalk[In, Out, M](in, 1)
	var err error
	for _, event := range t.events {
		if err = stream.Send(event); err != nil && !errors.Is(err, io.EOF) {
			break
		}
		var answer *Out
		if answer, err = stream.Recv(); err != nil {
			break
		}
		t.answers = append(t.answers, answer)
	}
	if err == nil {
		_ = stream.CloseSend()
		_, err = stream.Recv()
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return t.answer(&asked{}, err)
}

func sameStream[Out any, M interface {
	*Out
	proto.Message
}](t *testing.T, v vector, got, want Answer) {
	t.Helper()
	read := func(a Answer) string {
		parts := []string{fmt.Sprintf("%s %q %q %q %s", a.Fields[1], a.Fields[2], a.Fields[3], a.Fields[4], a.Fields[5])}
		for _, field := range a.Fields[6:] {
			var message Out
			if err := proto.Unmarshal(field, M(&message)); err != nil {
				t.Fatal(err)
			}
			printed, err := protojson.Marshal(M(&message))
			if err != nil {
				t.Fatal(err)
			}
			var content any
			if err := json.Unmarshal(printed, &content); err != nil {
				t.Fatal(err)
			}
			parts = append(parts, own.ReplaceAllString(string(encoded(content)), `"$1":"*"`))
		}
		return strings.Join(parts, " ")
	}
	if g, w := read(got), read(want); g != w {
		t.Errorf("%s %.400q\n  node   %s\n  vector %s", v.Op, v.In, g, w)
	}
}
