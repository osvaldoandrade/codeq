package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// TestATopicControllerOpensNoStream: the token of the topic controller opens
// neither the producer stream nor the worker stream, whatever else it carries
// and with allowProducerAsWorker on or off.
func TestATopicControllerOpensNoStream(t *testing.T) {
	const refusal = "a topic-controller token opens no stream"
	scopes := strings.Fields(isoWorkerScopes)
	for name, s := range workerSuites(t) {
		t.Run(name, func(t *testing.T) {
			s.t = t
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			produce := func(token string) error {
				stream, err := producerpb.NewProducerStreamClient(s.producerStreams()).Stream(ctx)
				if err != nil {
					return err
				}
				_ = stream.Send(&producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_Hello{Hello: &producerpb.Hello{Token: token}}})
				_, err = stream.Recv()
				_ = stream.CloseSend()
				return err
			}
			for which, token := range map[string]string{
				"alone":                             s.scopedToken(isoTenantA, []string{auth.ScopeTopicsManage}, nil),
				"with the scopes and grant of both": s.scopedToken(isoTenantA, append([]string{auth.ScopeAdmin, auth.ScopeTopicsManage}, scopes...), []string{"*"}),
			} {
				_, _, work := s.streamAs(ctx, token, "controller")
				for stream, err := range map[string]error{"producer": produce(token), "worker": work} {
					if status.Code(err) != codes.PermissionDenied || status.Convert(err).Message() != refusal {
						t.Errorf("%s, the %s stream: %v, want %s: %s", which, stream, err, codes.PermissionDenied, refusal)
					}
				}
			}
			// The same token without the scope of the controller opens both.
			both := s.scopedToken(isoTenantA, append([]string{auth.ScopeAdmin}, scopes...), []string{"*"})
			if _, _, err := s.streamAs(ctx, both, ""); err != nil {
				t.Errorf("a worker on the worker stream: %v", err)
			}
			if err := produce(both); err != nil {
				t.Errorf("a producer on the producer stream: %v", err)
			}
		})
	}
}
