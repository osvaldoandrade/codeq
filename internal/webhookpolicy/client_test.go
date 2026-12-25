package webhookpolicy

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// receiver is a callback destination on the loopback interface that counts
// the requests that reach it.
type receiver struct {
	server *httptest.Server
	hits   atomic.Int64
	port   string
}

func newReceiver(t *testing.T, handler http.HandlerFunc) *receiver {
	t.Helper()
	r := &receiver{}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.hits.Add(1)
		_, _ = io.Copy(io.Discard, req.Body)
		if handler != nil {
			handler(w, req)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(r.server.Close)
	_, port, err := net.SplitHostPort(r.server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	r.port = port
	return r
}

// url is the receiver's address under host, which must reach the loopback
// interface: "127.0.0.1" or a name that resolves to it.
func (r *receiver) url(host string) string {
	return "http://" + net.JoinHostPort(host, r.port) + "/hook"
}

// post sends one callback with the policy's client and returns the status
// code, or the error. The response body is read and closed, so the client
// keeps one connection for the whole test.
func post(t *testing.T, client *http.Client, rawURL string) (int, error) {
	t.Helper()
	resp, err := client.Post(rawURL, "application/json", strings.NewReader(`{"ok":true}`))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func clientOf(t *testing.T, cfg Config) *http.Client {
	t.Helper()
	client := mustPolicy(t, cfg).HTTPClient(5 * time.Second)
	t.Cleanup(client.CloseIdleConnections)
	return client
}

func TestClientDeliversWhenThePolicyAllows(t *testing.T) {
	rcv := newReceiver(t, nil)
	for name, cfg := range map[string]Config{
		"no restriction":                       {},
		"private networks denied, host named":  {DenyPrivateNetworks: true, AllowedHosts: []string{"127.0.0.1"}},
		"private networks denied, name listed": {DenyPrivateNetworks: true, AllowedHosts: []string{"localhost"}},
	} {
		host := "127.0.0.1"
		if len(cfg.AllowedHosts) > 0 {
			host = cfg.AllowedHosts[0]
		}
		before := rcv.hits.Load()
		status, err := post(t, clientOf(t, cfg), rcv.url(host))
		if err != nil || status != http.StatusNoContent || rcv.hits.Load() != before+1 {
			t.Errorf("%s: status %d, err %v, %d requests received; want the callback delivered", name, status, err, rcv.hits.Load()-before)
		}
	}
}

// TestClientRefusesAPrivateAddressBehindAName is the case only the
// connection check can catch: the URL names a host, the name resolves to the
// loopback interface, and a listener is there. The request never leaves.
func TestClientRefusesAPrivateAddressBehindAName(t *testing.T) {
	rcv := newReceiver(t, nil)
	client := clientOf(t, Config{DenyPrivateNetworks: true})

	// The name passes the URL check: nothing in it says where it leads.
	if err := mustPolicy(t, Config{DenyPrivateNetworks: true}).Check(rcv.url("localhost")); err != nil {
		t.Fatalf("the URL check refused a host name: %v", err)
	}
	status, err := post(t, client, rcv.url("localhost"))
	if reasonOf(err) != ReasonAddress || status != 0 {
		t.Fatalf("post to a name that resolves to loopback: status %d, err %v; want an address_not_public refusal", status, err)
	}
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op != "dial" {
		t.Fatalf("the refusal did not come from the connection: %v", err)
	}
	// Written as an address, the same destination is refused before a
	// connection is tried.
	_, err = post(t, client, rcv.url("127.0.0.1"))
	var dialErr *net.OpError
	if reasonOf(err) != ReasonAddress || errors.As(err, &dialErr) {
		t.Fatalf("post to a loopback address: %v; want an address_not_public refusal by the URL check", err)
	}
	if rcv.hits.Load() != 0 {
		t.Fatalf("%d requests reached the listener", rcv.hits.Load())
	}
}

// TestClientChecksEveryRedirect: an allowed destination cannot send the
// server on to one the policy refuses.
func TestClientChecksEveryRedirect(t *testing.T) {
	target := newReceiver(t, nil)
	// The first hop is reached by name; the redirect points at the same
	// interface by address, which the allowed hosts do not name.
	hop := newReceiver(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.url("127.0.0.1"), http.StatusTemporaryRedirect)
	})
	client := clientOf(t, Config{AllowedHosts: []string{"localhost"}})

	status, err := post(t, client, hop.url("localhost"))
	if reasonOf(err) != ReasonHost || status != 0 {
		t.Fatalf("redirect to a host that is not allowed: status %d, err %v; want a host_not_allowed refusal", status, err)
	}
	if hop.hits.Load() != 1 || target.hits.Load() != 0 {
		t.Fatalf("first hop got %d requests and the redirect target %d; want 1 and 0", hop.hits.Load(), target.hits.Load())
	}
}

// closeRecorder is a request body that records being closed.
type closeRecorder struct {
	io.Reader
	closed atomic.Bool
}

func (c *closeRecorder) Close() error { c.closed.Store(true); return nil }

func TestRefusedRequestClosesItsBody(t *testing.T) {
	client := clientOf(t, Config{AllowedSchemes: []string{"https"}})
	body := &closeRecorder{Reader: strings.NewReader("payload")}
	req, err := http.NewRequest(http.MethodPost, "http://example.com/hook", body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if reasonOf(err) != ReasonScheme {
		t.Fatalf("Do = %v, want a scheme_not_allowed refusal", err)
	}
	if !body.closed.Load() {
		t.Fatal("the body of a refused request was left open")
	}
}

func TestNilPolicyClientBehavesLikeAPlainClient(t *testing.T) {
	rcv := newReceiver(t, nil)
	var p *Policy
	client := p.HTTPClient(5 * time.Second)
	t.Cleanup(client.CloseIdleConnections)
	if status, err := post(t, client, rcv.url("127.0.0.1")); err != nil || status != http.StatusNoContent {
		t.Fatalf("status %d, err %v", status, err)
	}
	if client.Timeout != 5*time.Second {
		t.Fatalf("timeout %s", client.Timeout)
	}
}
