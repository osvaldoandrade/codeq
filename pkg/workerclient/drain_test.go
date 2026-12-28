package workerclient

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
)

// drain says that the server hands out no more tasks.
func (s *serverEnd) drain() {
	s.answers <- &workerpb.ServerEvent{Event: &workerpb.ServerEvent_Drain{Drain: &workerpb.Drain{GraceSeconds: 15}}}
}

// tenSeconds is a handler that takes that long, unless its context ends.
func tenSeconds(ctx context.Context, _ Task) Result {
	select {
	case <-time.After(10 * time.Second):
		return Completed(nil)
	case <-ctx.Done():
		return Failed(ctx.Err().Error())
	}
}

// TestAWorkerLeavesWhenTheServerAsks: no slot asks for another task, whether it waits for
// one, pauses, or has a handler that returns. The results go out, then the worker closes
// its side of the stream, and Run ends when the server has answered.
func TestAWorkerLeavesWhenTheServerAsks(t *testing.T) {
	for name, tc := range map[string]struct {
		batch int
		tasks []string
	}{
		"a task":  {1, []string{"slow"}},
		"a batch": {3, []string{"slow", "slower", "slowest"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := startWorker(t, Config{Concurrency: 3, BatchSize: tc.batch, IdleBackoff: time.Hour}, inFull, tenSeconds)
				server.ready(3)
				server.assign(tc.tasks...)
				server.refuse("internal") // this slot pauses for an hour
				synctest.Wait()
				began := time.Now()
				server.drain()
				server.drain()          // the second one is no news
				server.fail("internal") // and there is no slot for this one

				ev := server.next()
				results := ev.GetResultBatch().GetResults()
				if r := ev.GetResult(); r != nil {
					results = append(results, r)
				}
				if len(results) != len(tc.tasks) {
					t.Fatalf("the worker sent %v, want the results of %v", ev, tc.tasks)
				}
				for i, r := range results {
					if r.TaskId != tc.tasks[i] || r.Status != "COMPLETED" {
						t.Errorf("result %d is %v, want that of %s", i, r, tc.tasks[i])
					}
				}
				<-server.closed
				if took, want := time.Since(began), time.Duration(len(tc.tasks))*10*time.Second; took != want {
					t.Errorf("the worker closed its side after %s, want %s", took, want)
				}
				synctest.Wait()
				if len(server.sent) > 0 || len(server.ended) > 0 {
					t.Errorf("the worker sent %d more messages, or did not wait for the answer", len(server.sent))
				}
				close(server.answers)
				if err := <-server.ended; !errors.Is(err, ErrDraining) || status.Code(err) != codes.Unknown {
					t.Errorf("Run = %v, want ErrDraining and nothing else", err)
				}
			})
		})
	}
}

// TestALeavingWorkerThatIsCutOff: the server does not wait for ever, and neither has the
// program to.
func TestALeavingWorkerThatIsCutOff(t *testing.T) {
	over := status.Error(codes.Unavailable, "the time is over")
	for name, tc := range map[string]struct {
		cut  func(*serverEnd)
		want []error
	}{
		"by the server":  {func(s *serverEnd) { s.failure = over; close(s.answers) }, []error{ErrDraining, over}},
		"by the program": {func(s *serverEnd) { s.stop() }, []error{context.Canceled}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := startWorker(t, Config{}, inFull, tenSeconds)
				server.ready(1)
				server.assign("slow")
				server.drain()
				synctest.Wait()
				tc.cut(server)
				err := <-server.ended
				for _, want := range tc.want {
					if !errors.Is(err, want) {
						t.Errorf("Run = %v, want %v", err, want)
					}
				}
			})
		})
	}
}
