package producerclient

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"

	"github.com/osvaldoandrade/codeq/internal/testutil/scripted"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestRefusalCarriesTheCodeOfTheServer(t *testing.T) {
	err := refusal(&producerpb.CreateAck{Code: "task_id_conflict", ErrorMessage: "task_id_conflict: the task ID is taken"})
	if !errors.Is(err, domain.ErrTaskIDConflict) || domain.CodeOf(err) != "task_id_conflict" || err.Error() != "task_id_conflict: the task ID is taken" {
		t.Fatalf("refusal = %v (code %q)", err, domain.CodeOf(err))
	}
	var refused *domain.Error
	if !errors.As(err, &refused) || refused.Message != "the task ID is taken" {
		t.Fatalf("refusal = %+v; want the message without the code", refused)
	}
	// A code this client does not know still reaches the caller.
	if err := refusal(&producerpb.CreateAck{Code: "out_of_paper", ErrorMessage: "out_of_paper: come back later"}); domain.CodeOf(err) != "out_of_paper" {
		t.Fatalf("unknown code: %v", err)
	}
	// A server that predates the code field.
	if err := refusal(&producerpb.CreateAck{ErrorMessage: "command is required"}); err.Error() != "command is required" || errors.As(err, &refused) {
		t.Fatalf("refusal of an older server: %v", err)
	}
}

type oldService struct {
	producerpb.UnimplementedProducerStreamServer
	serve func(producerpb.ProducerStream_StreamServer) error
}

func (s oldService) Stream(stream producerpb.ProducerStream_StreamServer) error {
	return s.serve(stream)
}

// A session that the server does not take has an error, and one that goes on bears events
// that it does not know.
func TestWhatTheServerTellsASession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := scripted.New(t, 1, func(s *grpc.Server, serve func(producerpb.ProducerStream_StreamServer) error) {
			producerpb.RegisterProducerStreamServer(s, oldService{serve: serve})
		})
		c, err := New(Config{Addr: node.Addresses(), Token: "secret", Insecure: true, DialOptions: []grpc.DialOption{node.Dialer()}})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		type side = scripted.Side[producerpb.ProducerEvent, producerpb.ServerEvent]
		hello := &producerpb.ServerEvent{Event: &producerpb.ServerEvent_HelloAck{HelloAck: &producerpb.HelloAck{TenantId: "acme"}}}
		wrong := &producerpb.ServerEvent{Event: &producerpb.ServerEvent_Error{Error: &producerpb.ServerError{Code: "forbidden", Message: "no"}}}
		ack := func(seq uint64) *producerpb.ServerEvent {
			return &producerpb.ServerEvent{Event: &producerpb.ServerEvent_CreateAck{CreateAck: &producerpb.CreateAck{Seq: seq, Ok: true, TaskId: "t"}}}
		}
		connect := func(answer func(*side)) (*Session, *side, error) {
			came := make(chan *side)
			go func() {
				s := node.Next()
				answer(s)
				came <- s
			}()
			sess, err := c.Connect(t.Context())
			return sess, <-came, err
		}
		for want, answer := range map[string]func(*side){
			"server rejected hello: no (forbidden)": func(s *side) { s.Send(wrong) },
			"unexpected hello reply":                func(s *side) { s.Send(ack(1)) },
			"recv helloack":                         func(s *side) { s.End(codes.Unauthenticated) },
		} {
			if _, _, err := connect(answer); err == nil || !strings.HasPrefix(err.Error(), "producerclient: "+want) {
				t.Errorf("Connect returned %v, want %s", err, want)
			}
		}

		for want, code := range map[string]codes.Code{"stream closed": codes.OK, "stream closed: rpc error": codes.Unavailable} {
			sess, s, err := connect(func(s *side) { s.Send(hello) })
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				for _, event := range []*producerpb.ServerEvent{wrong, {}, ack(99), ack(s.Next().GetCreate().GetSeq())} {
					s.Send(event)
				}
				s.Next()
				s.End(code)
			}()
			if id, err := sess.Produce(t.Context(), CreateRequest{}); id != "t" || err != nil {
				t.Errorf("Produce returned %q, %v", id, err)
			}
			if results, err := sess.ProduceBatch(t.Context(), make([]CreateRequest, 2)); len(results) != 0 || err == nil || !strings.HasPrefix(err.Error(), "producerclient: "+want) {
				t.Errorf("ProduceBatch returned %v, %v, want %s", results, err, want)
			}
			if results, err := sess.ProduceBatch(t.Context(), nil); results != nil || err != nil {
				t.Errorf("a batch of nothing returned %v, %v", results, err)
			}
			if err := sess.Close(); err != nil {
				t.Error(err)
			}
		}
	})
}
