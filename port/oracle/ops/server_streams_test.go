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
	producers := producerv1.NewProducerStreamClient(connect(real.app.Config.ProducerStreamAddr))
	workers := workerv1.NewWorkerStreamClient(connect(real.app.Config.WorkerStreamAddr))
	for _, v := range stored(t)["streams"] {
		in := make(Args, len(v.In))
		for i := range v.In {
			in[i] = v.In[i]
		}
		tokens := tokenOf{in.claims(0)}
		real.prepare()
		real.changed = true
		real.began = time.Now()
		real.producer.now, real.worker.now = tokens, tokens
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		var got, want Answer
		if v.Op == "grpc.producer" {
			stream, err := producers.Stream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got, want = converse[producerv1.ProducerEvent, producerv1.ServerEvent](in, stream), v.answer()
			sameStream[producerv1.ServerEvent](real, v, got, want)
		} else {
			stream, err := workers.Stream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got, want = converse[workerv1.WorkerEvent, workerv1.ServerEvent](in, stream), v.answer()
			sameStream[workerv1.ServerEvent](real, v, got, want)
		}
		cancel()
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
	return t.answer(&asked{}, in, err)
}

func sameStream[Out any, M interface {
	*Out
	proto.Message
}](n *node, v vector, got, want Answer) {
	n.t.Helper()
	question := fmt.Sprintf("%s", v.In)
	node, world := clock{from: nodesBegan, now: n.began, question: question}, clock{from: theTime, now: theNow, question: question}
	read := func(a Answer, c *clock) string {
		parts := []string{fmt.Sprintf("%s %q %q %q %s", a.Fields[1], a.Fields[2], a.Fields[3], a.Fields[4], a.Fields[5])}
		for _, field := range a.Fields[6:] {
			var message Out
			n.must(proto.Unmarshal(field, M(&message)))
			printed, err := protojson.Marshal(M(&message))
			n.must(err)
			var content any
			n.must(json.Unmarshal(printed, &content))
			parts = append(parts, string(encoded(content)))
		}
		return c.plain(strings.Join(parts, " "))
	}
	g, w := read(got, &node), read(want, &world)
	if g != w {
		n.t.Errorf("%s %.400q\n  node   %s\n  vector %s", v.Op, v.In, g, w)
	} else if other := sameTimes(world, node, n.began.Sub(n.filled), time.Since(n.began)); other != "" {
		n.t.Errorf("%s %.400q: %s\n  %s", v.Op, v.In, other, g)
	}
	sameRecords(n.t, v, v.Out[0], n.left())
}
