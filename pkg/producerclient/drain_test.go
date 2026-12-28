package producerclient_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/drain"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/producer"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

// slowStore needs three seconds for a create, and for a batch.
type slowStore struct{}

func (slowStore) CreateTask(context.Context, domain.Command, string, int, string, int, string, string, string, time.Time, int, string) (*domain.Task, error) {
	time.Sleep(3 * time.Second)
	return &domain.Task{ID: "t"}, nil
}

func (slowStore) CreateTasks(creates []coretask.Create) []coretask.Created {
	time.Sleep(3 * time.Second)
	return slices.Repeat([]coretask.Created{{Task: &domain.Task{ID: "t"}}}, len(creates))
}

type anyToken struct{}

func (anyToken) Validate(string) (*auth.Claims, error) {
	return &auth.Claims{Subject: "p", EventTypes: []string{"*"}, Raw: map[string]any{"tenantId": "tenant"}}, nil
}

// connectInMemory opens a session on a server whose streams a notice ends, for a test in a
// bubble. The connection is in memory, so everything on it happens in the time of the
// bubble.
func connectInMemory(t *testing.T) (*producerclient.Session, *drain.Notice) {
	t.Helper()
	quiet := slog.New(slog.DiscardHandler)
	streams, listener, server := producer.New(slowStore{}, anyToken{}, quiet), bufconn.Listen(1<<20), grpc.NewServer()
	streams.Notice = drain.NewNotice()
	producerpb.RegisterProducerStreamServer(server, streams)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client, err := producerclient.New(producerclient.Config{
		Addr: "passthrough:///memory", Token: "t", Insecure: true, Logger: quiet,
		DialOptions: []grpc.DialOption{grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) })},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	session, err := client.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return session, streams.Notice
}

// TestAProducerLeavesWhenTheServerAsks: the creates on their way get their answers, and
// one that comes later is not sent. The stream ends with the last answer.
func TestAProducerLeavesWhenTheServerAsks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, notice := connectInMemory(t)
		request := producerclient.CreateRequest{Command: "render", Payload: []byte(`1`)}
		var calls sync.WaitGroup
		for range 3 {
			calls.Go(func() {
				if id, err := session.Produce(t.Context(), request); err != nil || id != "t" {
					t.Errorf("a create on its way got %q, %v", id, err)
				}
			})
		}
		calls.Go(func() {
			if results, err := session.ProduceBatch(t.Context(), []producerclient.CreateRequest{request}); err != nil || results[0].Err != nil {
				t.Errorf("a batch on its way got %v, %v", results, err)
			}
		})
		synctest.Wait()
		began := time.Now()
		notice.Give(began.Add(15 * time.Second))
		synctest.Wait()

		refused := func(when string) {
			if _, err := session.Produce(t.Context(), request); !errors.Is(err, producerclient.ErrDraining) {
				t.Errorf("a create %s got %v", when, err)
			}
			if _, err := session.ProduceBatch(t.Context(), []producerclient.CreateRequest{request}); !errors.Is(err, producerclient.ErrDraining) {
				t.Errorf("a batch %s got %v", when, err)
			}
			if err := t.Context().Err(); err != nil {
				t.Fatal(err)
			}
		}
		refused("after the notice")
		if waited := time.Since(began); waited != 0 {
			t.Errorf("the refusals took %s", waited)
		}
		calls.Wait()
		synctest.Wait()
		if open, unfinished := notice.Streams(); open != 0 || unfinished != 0 || time.Since(began) != 3*time.Second {
			t.Errorf("%d streams are open %s after the notice, and %d were cut", open, time.Since(began), unfinished)
		}
		refused("after the end")
		for range 2 {
			if err := session.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}
	})
}

// TestAnIdleProducerLeavesAtOnce: nothing is on its way.
func TestAnIdleProducerLeavesAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session, notice := connectInMemory(t)
		began := time.Now()
		notice.Give(began.Add(15 * time.Second))
		synctest.Wait()
		if open, _ := notice.Streams(); open != 0 || time.Since(began) != 0 {
			t.Errorf("%d streams are open %s after the notice", open, time.Since(began))
		}
		_ = session.Close()
	})
}
