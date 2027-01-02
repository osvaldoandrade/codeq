package topics

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
)

// TestATopicControllerOpensNoStream: the token of the topic controller opens
// neither the producer stream nor the worker stream, whatever else it carries.
func TestATopicControllerOpensNoStream(t *testing.T) {
	t.Parallel()
	const refusal = "a topic-controller token opens no stream"
	scopes := strings.Fields("codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result")
	s := suite.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	produce := func(token string) error {
		stream, err := producerv1.NewProducerStreamClient(s.ProducerStreams()).Stream(ctx)
		if err != nil {
			return err
		}
		_ = stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}})
		_, err = stream.Recv()
		_ = stream.CloseSend()
		return err
	}
	for which, token := range map[string]string{
		"alone":                             s.ScopedToken("tenant-a", []string{"codeq:topics:manage"}, nil),
		"with the scopes and grant of both": s.ScopedToken("tenant-a", append([]string{"codeq:admin", "codeq:topics:manage"}, scopes...), []string{"*"}),
	} {
		_, _, work := s.StreamAs(ctx, token, "controller")
		for stream, err := range map[string]error{"producer": produce(token), "worker": work} {
			if status.Code(err) != codes.PermissionDenied || status.Convert(err).Message() != refusal {
				t.Errorf("%s, the %s stream: %v, want %s: %s", which, stream, err, codes.PermissionDenied, refusal)
			}
		}
	}
	// The same token without the scope of the controller opens both.
	both := s.ScopedToken("tenant-a", append([]string{"codeq:admin"}, scopes...), []string{"*"})
	if _, _, err := s.StreamAs(ctx, both, ""); err != nil {
		t.Errorf("a worker on the worker stream: %v", err)
	}
	if err := produce(both); err != nil {
		t.Errorf("a producer on the producer stream: %v", err)
	}
}
