package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// withBothStreams serves workers and producers over gRPC on every node.
func withBothStreams(t *testing.T) func(*config.Config) {
	t.Helper()
	return func(cfg *config.Config) { cfg.WorkerStreamAddr, cfg.ProducerStreamAddr = freeAddr(t), freeAddr(t) }
}

// runWorker runs a worker for a command on the stream of a node. ended gets what Run
// returns.
func runWorker(t *testing.T, n *versionNode, command string, h workerclient.Handler) (ended <-chan error) {
	t.Helper()
	wait.Listening(t, n.app.Config.WorkerStreamAddr)
	worker, err := workerclient.New(workerclient.Config{
		Addr: n.app.Config.WorkerStreamAddr, Token: fwdToken, Commands: []string{command}, Concurrency: 2,
		Insecure: true, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	ran, over := make(chan error, 1), make(chan struct{})
	go func() { ran <- worker.Run(ctx, h); close(over) }()
	t.Cleanup(func() { stop(); <-over; _ = worker.Close() })
	return ran
}

// connectProducer opens a session on the producer stream of a node.
func connectProducer(t *testing.T, n *versionNode) *producerclient.Session {
	t.Helper()
	wait.Listening(t, n.app.Config.ProducerStreamAddr)
	client, err := producerclient.New(producerclient.Config{
		Addr: n.app.Config.ProducerStreamAddr, Token: fwdToken, Insecure: true, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close(); _ = client.Close() })
	return session
}

// clientsOnStreams puts a worker and a producer on the streams of a node. The function it
// returns waits until the node has told both to leave.
func clientsOnStreams(t *testing.T, n *versionNode) (awaitEnd func()) {
	t.Helper()
	ran := runWorker(t, n, "NOTHING", func(context.Context, workerclient.Task) workerclient.Result { return workerclient.Completed(nil) })
	session := connectProducer(t, n)
	return func() {
		t.Helper()
		if err := <-ran; !errors.Is(err, workerclient.ErrDraining) {
			t.Errorf("Run = %v, want ErrDraining", err)
		}
		wait.Until(t, wait.DefaultTimeout, "the producer to be told to leave", func() bool {
			_, err := session.Produce(t.Context(), producerclient.CreateRequest{Command: "NOTHING", Payload: []byte(`1`)})
			return errors.Is(err, producerclient.ErrDraining)
		})
	}
}

// TestTheStreamsOfANodeThatStops end without a loss. What a worker reports on its stream
// only a leader can store, so the node keeps its shards until the worker has reported.
func TestTheStreamsOfANodeThatStops(t *testing.T) {
	const shards = 2
	c, _ := startSharded(t, shards, withBothStreams(t))
	leader := c.gather(shards)
	leader.app.drain.balancer = 0
	session := connectProducer(t, leader)
	create := func(command string) (string, error) {
		return session.Produce(t.Context(), producerclient.CreateRequest{Command: command, Payload: []byte(`{}`)})
	}
	kept := map[string]domain.TaskStatus{} // the tasks that the node has acknowledged
	rendered, err := create("RENDER")
	if err != nil {
		t.Fatal(err)
	}
	kept[rendered] = domain.StatusCompleted
	started, finish := make(chan struct{}), make(chan struct{})
	ran := runWorker(t, leader, "RENDER", func(context.Context, workerclient.Task) workerclient.Result {
		close(started)
		<-finish
		return workerclient.Completed(nil)
	})
	<-started

	began, stopped := time.Now(), make(chan struct{})
	go func() { c.drain(leader); close(stopped) }()
	for err == nil {
		var id string
		if id, err = create("ARCHIVE"); err == nil {
			kept[id] = domain.StatusPending
		}
	}
	if !errors.Is(err, producerclient.ErrDraining) {
		t.Errorf("after %d creates the producer got %v, want ErrDraining", len(kept), err)
	}
	select {
	case <-stopped:
		t.Error("the node has stopped while a worker had a task")
	default:
	}
	close(finish)
	if err := <-ran; !errors.Is(err, workerclient.ErrDraining) || status.Code(err) != codes.Unknown {
		t.Errorf("Run = %v, want ErrDraining and nothing else", err)
	}
	<-stopped
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("the node stopped %s after the signal, its clients had left long before", took)
	}
	heir := c.nodes[slices.IndexFunc(c.nodes, func(n *versionNode) bool { return n != leader })]
	for id, want := range kept {
		var task domain.Task
		if code, body := doJSON(t, t.Context(), http.MethodGet, heir.server.URL+pathTasks+"/"+id, fwdToken, nil, &task); code != http.StatusOK || task.Status != want {
			t.Errorf("task %s was acknowledged, and %s has %d %s; want it %s", id, heir.id, code, body, want)
		}
	}
}

// TestAStopEndsInTime although a worker on a stream never ends, a claim waits for longer
// than the grace period, and the others are gone.
func TestAStopEndsInTime(t *testing.T) {
	const shards, grace = 2, 6 * time.Second
	for name, others := range map[string]bool{"in a cluster": true, "without a quorum": false} {
		t.Run(name, func(t *testing.T) {
			c, _ := startSharded(t, shards, withBothStreams(t), func(cfg *config.Config) { cfg.Shutdown.GracePeriodSeconds = int(grace.Seconds()) })
			leader := c.gather(shards)
			session := connectProducer(t, leader)
			if _, err := session.Produce(t.Context(), producerclient.CreateRequest{Command: "RENDER", Payload: []byte(`{}`)}); err != nil {
				t.Fatal(err)
			}
			started, forever := make(chan struct{}), make(chan struct{})
			ran := runWorker(t, leader, "RENDER", func(context.Context, workerclient.Task) workerclient.Result {
				close(started)
				<-forever
				return workerclient.Completed(nil)
			})
			defer func() { close(forever); <-ran }()
			<-started
			answered := make(chan struct{})
			go func() {
				defer close(answered)
				doJSON(t, context.Background(), http.MethodPost, leader.server.URL+pathClaim, fwdToken,
					map[string]any{keyCommands: []string{"NOTHING"}, fwdLease: 60, "waitSeconds": 30}, nil)
			}()
			if !others {
				for _, n := range c.nodes {
					if n != leader {
						n.stop()
					}
				}
			}
			began := time.Now()
			c.drain(leader)
			if took := time.Since(began); took > grace {
				t.Errorf("the node stopped after %s, its grace period is %s", took, grace)
			}
			<-answered
		})
	}
}
