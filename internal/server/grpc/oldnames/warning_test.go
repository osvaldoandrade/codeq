package oldnames_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/osvaldoandrade/codeq/internal/server/grpc/oldnames"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/producer"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/worker"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// warnings returns the lines in log about old names, as "<route> of <tenant>". Each has
// to say what to do.
func warnings(t *testing.T, log string) (about []string) {
	t.Helper()
	for text := range strings.Lines(log) {
		var line struct{ Level, Msg, Event, Route, TenantID string }
		if err := json.Unmarshal([]byte(text), &line); err != nil {
			t.Fatal(err)
		}
		if line.Event != "codeq_deprecated_stream" {
			continue
		}
		about = append(about, line.Route+" of "+line.TenantID)
		for _, want := range []string{"v1.0.0", "Go clients", ".proto", oldnames.Page} {
			if line.Level != "WARN" || !strings.Contains(line.Msg, want) {
				t.Errorf("want a warning that mentions %q: %s", want, text)
			}
		}
	}
	return about
}

// TestEveryTenantIsWarnedAboutOnce: however many streams its clients open.
func TestEveryTenantIsWarnedAboutOnce(t *testing.T) {
	var log bytes.Buffer
	var warning oldnames.Warning
	logger := slog.New(slog.NewJSONHandler(&log, nil))
	for _, tenant := range []string{"acme", "acme", "globex", "acme"} {
		warning.Log(t.Context(), logger, "a stream", tenant)
	}
	if got, want := warnings(t, log.String()), []string{"a stream of acme", "a stream of globex"}; !slices.Equal(got, want) {
		t.Errorf("warned about %q, want %q", got, want)
	}
}

type goodToken struct{}

func (goodToken) Validate(token string) (*auth.Claims, error) {
	if token != "good" {
		return nil, errors.New("not a token")
	}
	return &auth.Claims{Subject: "someone", EventTypes: []string{"*"}, Scopes: []string{"codeq:claim"}, Raw: map[string]any{"tenantId": "acme"}}, nil
}

// TestOnlyAnOldNameIsWarnedAbout: a client that opens its stream by the name of v1 is no
// reason for a warning, and neither is one whose token is refused.
func TestOnlyAnOldNameIsWarnedAbout(t *testing.T) {
	var log bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&log, nil))
	listener, server := bufconn.Listen(1<<16), grpc.NewServer()
	worker.New(nil, nil, goodToken{}, logger, 60).Register(server)
	producer.New(nil, goodToken{}, logger).Register(server)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	conn, err := grpc.NewClient("passthrough:///memory", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// answered says Hello on a new stream and returns the status of the answer.
	answered := func(method string, hello proto.Message) codes.Code {
		stream, err := conn.NewStream(t.Context(), &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, method)
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.SendMsg(hello); err != nil {
			t.Fatal(err)
		}
		return status.Code(stream.RecvMsg(&emptypb.Empty{}))
	}
	asWorker := func(token string) proto.Message {
		return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token}}}
	}
	asProducer := func(token string) proto.Message {
		return &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}}
	}
	for _, tc := range []struct {
		method string
		hello  func(token string) proto.Message
		want   []string
	}{
		{workerv1.WorkerStream_Stream_FullMethodName, asWorker, nil},
		{producerv1.ProducerStream_Stream_FullMethodName, asProducer, nil},
		{workerpb.WorkerStream_Stream_FullMethodName, asWorker, []string{"grpc_worker_stream of acme"}},
		{producerpb.ProducerStream_Stream_FullMethodName, asProducer, []string{"grpc_producer_stream of acme"}},
	} {
		log.Reset()
		if got := answered(tc.method, tc.hello("bad")); got != codes.Unauthenticated {
			t.Errorf("%s: a bad token gets %s", tc.method, got)
		}
		if got := warnings(t, log.String()); len(got) != 0 {
			t.Errorf("%s: warned about %q for a client that was refused", tc.method, got)
		}
		for range 2 {
			if got := answered(tc.method, tc.hello("good")); got != codes.OK {
				t.Errorf("%s: Hello gets %s", tc.method, got)
			}
		}
		if got := warnings(t, log.String()); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: warned about %q, want %q", tc.method, got, tc.want)
		}
	}
}
