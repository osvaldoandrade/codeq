package raft

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/certs"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// logBuffer is a log that several goroutines write to while a test reads it.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// take returns the lines written since the last call.
func (b *logBuffer) take(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var lines []map[string]any
	for line := range strings.Lines(b.buf.String()) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		lines = append(lines, entry)
	}
	b.buf.Reset()
	return lines
}

// newSecurity returns the security of a node in strict mode with a certificate
// of ca, which is also the CA it trusts.
func newSecurity(t *testing.T, ca *pki.CA, log io.Writer) *Security {
	t.Helper()
	files := pki.Write(t, t.TempDir(), ca.Issue(t, "node"), ca)
	source, err := certs.Open(certs.Files{
		Setting: "tls.raft", Cert: files.Cert, Key: files.Key, CA: files.CA,
		Uses: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	accept, dial := source.Nodes(tls.VersionTLS12)
	return &Security{Accept: accept, Dial: dial, Logger: slog.New(slog.NewJSONHandler(log, nil))}
}

// openTestTransport opens the transport of one shard, on a listener that it
// shares or on one of its own, and grants every vote it is asked for.
func openTestTransport(t *testing.T, mux bool, security *Security) *hraft.NetworkTransport {
	t.Helper()
	cfg := Config{SelfID: "node", BindAddr: "127.0.0.1:0", Security: security}
	if mux {
		acceptor, err := NewMuxAcceptorAdvertising(cfg.BindAddr, "", security, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = acceptor.Close() })
		if cfg.StreamLayer, err = acceptor.RegisterGroup(3); err != nil {
			t.Fatal(err)
		}
	}
	opened, err := openTransport(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The library's own transport, without what this package puts around it, can
	// close the connections that it keeps open.
	transport := opened.(*heartbeatTransport).networkTransport.(pipelineTransport).networkTransport.(electionTransport).networkTransport.(*hraft.NetworkTransport)
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = transport.Close()
		transport.CloseStreams()
	})
	go func() {
		for {
			select {
			case rpc := <-transport.Consumer():
				rpc.Respond(&hraft.RequestVoteResponse{Term: 7, Granted: true}, nil)
			case <-done:
				return
			}
		}
	}()
	return transport
}

// connections returns the value of codeq_raft_connections_total for the
// direction and the outcome.
func connections(t *testing.T, direction, outcome string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "codeq_raft_connections_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := make(map[string]string)
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["direction"] == direction && labels["outcome"] == outcome {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}

const candidate = "the-candidate-that-asks"

// askForVote sends one RPC to the transport at target.
func askForVote(from *hraft.NetworkTransport, target hraft.ServerAddress) error {
	request := &hraft.RequestVoteRequest{RPCHeader: hraft.RPCHeader{ID: []byte(candidate), Addr: []byte(candidate)}, Term: 7}
	var answer hraft.RequestVoteResponse
	if err := from.RequestVote("peer", target, request, &answer); err != nil {
		return err
	}
	if !answer.Granted || answer.Term != 7 {
		return errors.New("the vote was not granted")
	}
	return nil
}

// forget makes the next refusal of every host one that the log mentions.
func (r *refusals) forget() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.said = nil
}

// listeners are the two ways a shard listens: on the port that all shards
// share, or on one of its own. The value is whether it is the shared one.
var listeners = map[string]bool{"shared listener": true, "own listener": false}

// Why the switch takes three restarts: a node understands the peers that are
// one step ahead or behind, in both directions, and none that are further away.
func TestEachStepOfTheSwitchUnderstandsItsNeighbors(t *testing.T) {
	for name, mux := range listeners {
		t.Run(name, func(t *testing.T) {
			ca := pki.NewCA(t, "cluster")
			steps := []string{"off", "permissive", "permissive, dialing TLS", "strict"}
			nodes := make([]*hraft.NetworkTransport, len(steps))
			for i := range steps {
				var security *Security
				if i > 0 {
					security = newSecurity(t, ca, io.Discard)
					security.AcceptPlaintext, security.DialPlaintext = i < 3, i < 2
				}
				nodes[i] = openTestTransport(t, mux, security)
			}
			for i, from := range nodes {
				for j, to := range nodes {
					err := askForVote(from, to.LocalAddr())
					// Without TLS the call reaches everybody who still takes it, and
					// with TLS everybody who has a certificate.
					if want := i < 2 && j < 3 || i >= 2 && j > 0; (err == nil) != want {
						t.Errorf("a node that is %s calls one that is %s: %v, want reached = %v", steps[i], steps[j], err, want)
					}
					if neighbors := i-j < 2 && j-i < 2; neighbors && err != nil {
						t.Errorf("neighbors %s and %s do not understand each other: %v", steps[i], steps[j], err)
					}
				}
			}
		})
	}
}

// tap relays connections to target and keeps what the caller sends.
func tap(t *testing.T, target hraft.ServerAddress) (addr hraft.ServerAddress, sent *logBuffer) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	sent = &logBuffer{}
	go func() {
		for {
			in, err := listener.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", string(target))
			if err != nil {
				_ = in.Close()
				continue
			}
			go func() {
				// Recorded before it is passed on, so the answer comes later.
				_, _ = io.Copy(io.MultiWriter(sent, out), in)
				_ = out.Close()
			}()
			go func() {
				_, _ = io.Copy(in, out)
				_ = in.Close()
			}()
		}
	}()
	return hraft.ServerAddress(listener.Addr().String()), sent
}

// The group of the shared listener and the calls travel inside TLS.
func TestNothingButTLSIsOnTheWire(t *testing.T) {
	for name, mux := range listeners {
		t.Run(name, func(t *testing.T) {
			ca := pki.NewCA(t, "cluster")
			for name, tc := range map[string]struct {
				security func() *Security
				readable bool
			}{
				"strict": {func() *Security { return newSecurity(t, ca, io.Discard) }, false},
				"off":    {func() *Security { return nil }, true},
			} {
				from, to := openTestTransport(t, mux, tc.security()), openTestTransport(t, mux, tc.security())
				addr, sent := tap(t, to.LocalAddr())
				if err := askForVote(from, addr); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				sent.mu.Lock()
				wire := bytes.Clone(sent.buf.Bytes())
				sent.mu.Unlock()
				if bytes.Contains(wire, []byte(candidate)) != tc.readable || (wire[0] == recordHandshake) == tc.readable {
					t.Errorf("%s: the caller sent %q, want readable = %v", name, wire, tc.readable)
				}
			}
		})
	}
}

// A cluster that requires TLS lets nobody speak Raft who has no certificate of
// its CA, and it does not speak to them either.
func TestWhoMaySpeakRaft(t *testing.T) {
	for name, mux := range listeners {
		t.Run(name, func(t *testing.T) {
			cluster, stranger := pki.NewCA(t, "cluster"), pki.NewCA(t, "stranger")
			var log logBuffer
			security := newSecurity(t, cluster, &log)
			// Long enough for a handshake on a slow machine, and short enough for the
			// client below that says nothing.
			security.timeout = 2 * time.Second
			node := openTestTransport(t, mux, security)

			// A client that says nothing holds nobody up, and is hung up on.
			silent, err := net.Dial("tcp", string(node.LocalAddr()))
			if err != nil {
				t.Fatal(err)
			}
			defer silent.Close()
			if err := askForVote(openTestTransport(t, mux, newSecurity(t, cluster, io.Discard)), node.LocalAddr()); err != nil {
				t.Fatalf("a peer with a certificate of the cluster: %v", err)
			}
			_ = silent.SetReadDeadline(time.Now().Add(wait.DefaultTimeout))
			if _, err := silent.Read(make([]byte, 1)); err == nil || errors.Is(err, net.ErrClosed) || strings.Contains(err.Error(), "timeout") {
				t.Errorf("a client that says nothing: %v, want it hung up on", err)
			}
			if lines := log.take(t); len(lines) != 0 {
				t.Errorf("logged %v, want nothing about a peer or a client that says nothing", lines)
			}

			foreign := newSecurity(t, stranger, io.Discard)
			unknown := foreign.Dial.Clone()
			unknown.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &tls.Certificate{}, nil }
			unknown.VerifyConnection = nil
			posing := foreign.Dial.Clone()
			posing.VerifyConnection = nil // it would not notice that it is in the wrong cluster
			// A client of the API whose certificate comes from the CA of the nodes.
			apiClient := cluster.Issue(t, "client", pki.For(x509.ExtKeyUsageClientAuth)).TLS(t)
			client := unknown.Clone()
			client.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &apiClient, nil }
			for name, tc := range map[string]struct {
				caller *Security
				reason string
			}{
				"without TLS":                         {nil, errPlaintextPeer.Error()},
				"without a certificate":               {&Security{Dial: unknown}, "didn't provide a certificate"},
				"with the certificate of another one": {&Security{Dial: posing}, "unknown authority"},
				"with a certificate for clients":      {&Security{Dial: client}, "good for a server and for a client, and this one is not"},
			} {
				security.refusals.forget()
				failed := connections(t, "accepted", "failed")
				caller := openTestTransport(t, mux, tc.caller)
				for range 2 {
					if err := askForVote(caller, node.LocalAddr()); err == nil {
						t.Errorf("a caller %s got a vote", name)
					}
				}
				var lines []map[string]any
				wait.Until(t, wait.DefaultTimeout, "two refused connections and the log line about them", func() bool {
					lines = append(lines, log.take(t)...)
					return connections(t, "accepted", "failed")-failed == 2 && len(lines) > 0
				})
				if len(lines) != 1 || lines[0]["event"] != "codeq_raft_connection_refused" || !strings.Contains(lines[0]["err"].(string), tc.reason) {
					t.Errorf("logged %v for a caller %s, want one line with %q", lines, name, tc.reason)
				}
			}

			// The other way around: what listens at the address of a peer is asked
			// for its certificate too.
			failed := connections(t, "dialed", "failed")
			if err := askForVote(node, openTestTransport(t, mux, foreign).LocalAddr()); !errors.As(err, new(x509.UnknownAuthorityError)) {
				t.Errorf("calling a node of another cluster: %v, want its certificate refused", err)
			}
			if err := askForVote(node, openTestTransport(t, mux, nil).LocalAddr()); err == nil || !strings.HasPrefix(err.Error(), "TLS with the Raft peer at ") {
				t.Errorf("calling a node without TLS: %v, want an error that says so", err)
			}
			if got := connections(t, "dialed", "failed") - failed; got != 2 {
				t.Errorf("%v failed connections counted, want 2", got)
			}
		})
	}
}

// The address a shard listens on is the one it announces, with TLS as without.
func TestASecureShardDoesNotAnnounceAWildcard(t *testing.T) {
	security := newSecurity(t, pki.NewCA(t, "cluster"), io.Discard)
	for name, addr := range map[string]string{"a wildcard": "[::]:0", "an address that is not there": "192.0.2.1:7000"} {
		if transport, err := openTransport(Config{SelfID: "node", BindAddr: addr, Security: security}); err == nil {
			t.Errorf("listening on %s (%s) succeeded: %v", name, addr, transport.LocalAddr())
		}
	}
}

// The transport closes connections it has not read from, too.
func TestAnAcceptedConnectionThatIsClosed(t *testing.T) {
	security := newSecurity(t, pki.NewCA(t, "cluster"), io.Discard)
	layer, err := listenSecure("127.0.0.1:0", security)
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()
	for name, send := range map[string][]byte{"unread": nil, "refused": []byte("GET / HTTP/1.1\r\n\r\n")} {
		client, err := net.Dial("tcp", layer.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = client.Write(send)
		conn, err := layer.Accept()
		if err != nil {
			t.Fatal(err)
		}
		if send != nil {
			if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Errorf("%s: Read = %v, want io.EOF", name, err)
			}
			if _, err := conn.Write([]byte("no")); !errors.Is(err, io.EOF) {
				t.Errorf("%s: Write = %v, want io.EOF", name, err)
			}
		}
		if err := conn.Close(); err != nil {
			t.Errorf("%s: Close = %v", name, err)
		}
		_ = client.SetReadDeadline(time.Now().Add(wait.DefaultTimeout))
		if _, err := io.ReadAll(client); err != nil && strings.Contains(err.Error(), "timeout") {
			t.Errorf("%s: the connection is still open", name)
		}
		_ = client.Close()
	}
}

func TestTheLogRepeatsARefusalOnceAMinute(t *testing.T) {
	var r refusals
	start := time.Now()
	for i, step := range []struct {
		host  string
		after time.Duration
		want  bool
	}{
		{"10.0.0.1", 0, true},
		{"10.0.0.1", time.Second, false},
		{"10.0.0.2", time.Second, true},
		{"10.0.0.1", 59 * time.Second, false},
		{"10.0.0.1", 60 * time.Second, true},
		{"10.0.0.1", 61 * time.Second, false},
	} {
		if got := r.due(step.host, start.Add(step.after)); got != step.want {
			t.Errorf("step %d: due(%s) after %s = %v, want %v", i, step.host, step.after, got, step.want)
		}
	}
	for i := range 10 * maxRefusedHosts {
		r.due(net.IPv4(10, 1, byte(i>>8), byte(i)).String(), start)
	}
	if len(r.said) > maxRefusedHosts {
		t.Errorf("%d hosts are remembered after a scan, want %d at most", len(r.said), maxRefusedHosts)
	}
}
