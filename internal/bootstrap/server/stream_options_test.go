package server

import (
	"context"
	"crypto/tls"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/drain"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
)

// The limits of a connection to a stream listener, in fake time: the server has
// the options of the two listeners, and its connections are in memory.

// optionsServer serves streams that stay open for as long as their connection.
func optionsServer(security *tls.Config) (handle *grpcServerHandle, dial func(context.Context) (net.Conn, error), open *atomic.Int64) {
	open = new(atomic.Int64)
	hold := func(_ any, stream grpc.ServerStream) error {
		open.Add(1)
		defer open.Add(-1)
		<-stream.Context().Done()
		return nil
	}
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(append(streamOptions(limits.Limits{}, security), grpc.UnknownServiceHandler(hold))...)
	go func() { _ = server.Serve(listener) }()
	return &grpcServerHandle{srv: server, lis: listener}, listener.DialContext, open
}

func openStream(ctx context.Context, conn *grpc.ClientConn) error {
	_, err := conn.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, "/any.Service/Stream")
	return err
}

func dialMemory(t *testing.T, dial func(context.Context) (net.Conn, error), more ...grpc.DialOption) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///memory", append(more, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return dial(ctx) }))...)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// TestASilentConnectionDoesNotHoldUpTheStop: a server that stops waits for the
// connections whose handshake goes on, whatever its own patience is, so
// connectTimeout is the most that they can take.
func TestASilentConnectionDoesNotHoldUpTheStop(t *testing.T) {
	certificate := pki.NewCA(t, "ca").Issue(t, "node").TLS(t)
	for name, security := range map[string]*tls.Config{"plaintext": nil, "TLS": {Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				handle, dial, _ := optionsServer(security)
				silent, err := dial(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer silent.Close()
				synctest.Wait()
				began := time.Now()
				patience, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				stopGRPCServer(patience, handle)
				if took := time.Since(began); took != connectTimeout {
					t.Errorf("the server stopped after %s, want %s", took, connectTimeout)
				}
			})
		})
	}
}

// TestAStopWaitsForStreamsOnly: once the last worker or producer has left, a stop goes
// on, whatever else keeps the gRPC server from its end.
func TestAStopWaitsForStreamsOnly(t *testing.T) {
	const patience = 15 * time.Second
	for name, tc := range map[string]struct {
		silent bool          // a connection that never says a word
		other  bool          // a stream of a service that is not told to end
		worker time.Duration // when the worker leaves, if there is one
		want   time.Duration
	}{
		"nobody is there":                  {},
		"a silent connection":              {silent: true, want: emptyTime},
		"a stream that nobody tells":       {other: true, want: emptyTime},
		"a worker":                         {worker: 3 * time.Second, want: 3 * time.Second},
		"a worker and a silent connection": {worker: 3 * time.Second, silent: true, want: 3*time.Second + emptyTime},
		"a worker who does not leave":      {worker: time.Hour, silent: true, want: patience},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				notice := drain.NewNotice()
				serve := func(_ any, stream grpc.ServerStream) error {
					if method, _ := grpc.MethodFromServerStream(stream); method != workerMethod {
						<-stream.Context().Done()
						return nil
					}
					call, leave := notice.Join()
					defer leave()
					<-call.Given()
					select {
					case <-time.After(tc.worker):
					case <-stream.Context().Done():
					}
					return nil
				}
				listener := bufconn.Listen(1 << 20)
				server := grpc.NewServer(append(streamOptions(limits.Limits{}, nil), grpc.UnknownServiceHandler(serve))...)
				go func() { _ = server.Serve(listener) }()
				handle := &grpcServerHandle{srv: server, lis: listener, notice: notice}
				open := func(method string) {
					conn := dialMemory(t, listener.DialContext)
					t.Cleanup(func() { _ = conn.Close() })
					if _, err := conn.NewStream(t.Context(), &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, method); err != nil {
						t.Fatal(err)
					}
				}
				if tc.worker > 0 {
					open(workerMethod)
				}
				if tc.other {
					open("/any.Service/Stream")
				}
				if tc.silent {
					silent, err := listener.DialContext(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					defer silent.Close()
				}
				synctest.Wait()

				began := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), patience)
				awaitStreams(ctx, handle)
				took := time.Since(began)
				cancel()
				// A stream can end right after it was seen.
				if took < tc.want-emptyLook || took > tc.want+cutTime {
					t.Errorf("the stop went on after %s, want %s", took, tc.want)
				}
				server.Stop()
			})
		})
	}
}

// workerMethod is the stream that is told to end in TestAStopWaitsForStreamsOnly.
const workerMethod = "/worker/Stream"

// cable is the connection of a client that can vanish without a word, as a
// machine that loses its network does.
type cable struct {
	net.Conn
	cut *atomic.Bool
}

func (c cable) Write(data []byte) (int, error) {
	if c.cut.Load() {
		return len(data), nil
	}
	return c.Conn.Write(data)
}

// TestTheStreamOfAClientThatVanishedEnds, and the one of a client that has nothing
// to say does not: its gRPC library answers for it.
func TestTheStreamOfAClientThatVanishedEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handle, dial, open := optionsServer(nil)
		defer handle.srv.Stop()
		cut := new(atomic.Bool)
		conn := dialMemory(t, func(ctx context.Context) (net.Conn, error) {
			line, err := dial(ctx)
			return cable{line, cut}, err
		})
		defer conn.Close()
		if err := openStream(t.Context(), conn); err != nil {
			t.Fatal(err)
		}
		time.Sleep(24*time.Hour + time.Second) // a second after an answer
		if open.Load() != 1 {
			t.Fatal("the stream of a client that is there has ended")
		}
		cut.Store(true)
		most := silenceTimeout + answerTimeout
		time.Sleep(most)
		synctest.Wait()
		if open.Load() != 0 {
			t.Errorf("the stream of a client that vanished %s ago is open", most)
		}
	})
}

// TestAClientMayAskWhetherTheServerIsThere: a client that sends pings keeps its
// connection, also when it has nothing else to say for a day.
func TestAClientMayAskWhetherTheServerIsThere(t *testing.T) {
	for name, every := range map[string]time.Duration{"the Go clients of codeQ": 30 * time.Second, "as often as gRPC lets it": 10 * time.Second} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				handle, dial, open := optionsServer(nil)
				defer handle.srv.Stop()
				conn := dialMemory(t, dial, grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: every, Timeout: 15 * time.Second}))
				defer conn.Close()
				if err := openStream(t.Context(), conn); err != nil {
					t.Fatal(err)
				}
				time.Sleep(24 * time.Hour)
				synctest.Wait()
				if open.Load() != 1 {
					t.Error("the server has ended the connection")
				}
			})
		})
	}
}

// TestOneMoreStreamWaitsForItsTurn: a connection has a limit for its streams, and
// the client keeps to it.
func TestOneMoreStreamWaitsForItsTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handle, dial, open := optionsServer(nil)
		defer handle.srv.Stop()
		conn := dialMemory(t, dial)
		defer conn.Close()
		first, end := context.WithCancel(t.Context())
		defer end()
		for i := range maxStreamsPerConnection {
			ctx := t.Context()
			if i == 0 {
				ctx = first
			}
			if err := openStream(ctx, conn); err != nil {
				t.Fatalf("stream %d: %v", i, err)
			}
		}
		for _, turn := range []struct {
			when string
			want codes.Code
		}{{"while all streams are open", codes.DeadlineExceeded}, {"after one has ended", codes.OK}} {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if err := openStream(ctx, conn); status.Code(err) != turn.want {
				t.Errorf("one more stream %s: %v, want %s", turn.when, err, turn.want)
			}
			synctest.Wait()
			if got := open.Load(); got != maxStreamsPerConnection {
				t.Errorf("%d streams are open %s, want %d", got, turn.when, maxStreamsPerConnection)
			}
			end()
		}
	})
}
