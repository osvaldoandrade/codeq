package leaderforward

import (
	"bytes"
	"crypto/tls"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/certs"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
)

// openCerts returns the certificate of a node and the CA it trusts, as the
// server loads them.
func openCerts(t *testing.T, ca *pki.CA, changes ...pki.Change) *certs.Source {
	t.Helper()
	files := pki.Write(t, t.TempDir(), ca.Issue(t, selfID, changes...), ca)
	source, err := certs.Open(certs.Files{Setting: "tls.http", Cert: files.Cert, Key: files.Key, CA: files.CA}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// The HTTP listener of the leader has a certificate and requires one of its
// clients. A follower that shows the right one gets the answer. A follower
// that cannot connect answers 503, which the client may retry, and its log
// says what the operator has to correct.
func TestForwardToALeaderThatRequiresCertificates(t *testing.T) {
	ca := pki.NewCA(t, "cluster")
	var served atomic.Int32
	leader := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		accepted(w, r)
	}))
	leader.Config.ErrorLog = log.New(io.Discard, "", 0)
	leader.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{ca.Issue(t, "leader").TLS(t)},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: ca.Pool(),
	}
	leader.StartTLS()
	t.Cleanup(leader.Close)
	address := leader.Listener.Addr().String()

	own := openCerts(t, ca)
	expired := openCerts(t, ca, pki.Valid(time.Now().Add(-time.Hour), time.Now().Add(-time.Minute)))
	for name, tc := range map[string]struct {
		leader string
		dialer *certs.Dialer
		reason string // in the log of the follower, empty when the request arrives
	}{
		"with a certificate of the cluster":  {"https://" + address, &certs.Dialer{CA: own, Own: own, Required: true}, ""},
		"with a certificate that expired":    {"https://" + address, &certs.Dialer{CA: own, Own: expired, Required: true}, "tls.http.certFile: "},
		"without trust in the CA":            {"https://" + address, nil, "failed to verify certificate"},
		"in plaintext, before it has a cert": {"http://" + address, nil, "raft.peerHTTPAddrs has an http:// address"},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			cfg := Config{
				Peers:  nodes(map[string]string{selfID: selfURL, "codeq-2": tc.leader}),
				SelfID: selfID,
				Groups: []Leadership{follower(tc.leader)},
				Logger: slog.New(slog.NewJSONHandler(&logs, nil)), LeaderWait: 10 * time.Millisecond,
			}
			if tc.dialer != nil {
				tc.dialer.Timeout = DialTimeout
				cfg.DialTLS = tc.dialer.DialTLS
			}
			f := New(cfg)
			t.Cleanup(f.client.CloseIdleConnections)
			before := served.Load()
			rec := do(engine(f.Single(), nil), testRoute+"?secret=payload", `{}`, nil)
			if tc.reason == "" {
				if rec.Code != http.StatusAccepted || served.Load() != before+1 {
					t.Errorf("answered %d %s after %d requests, want the answer of the leader", rec.Code, rec.Body, served.Load()-before)
				}
				return
			}
			expectUnavailable(t, rec, name)
			if served.Load() != before {
				t.Error("the leader got the request")
			}
			if line := logs.String(); !strings.Contains(line, `"result":"error"`) || !strings.Contains(line, tc.reason) || strings.Contains(line, "payload") {
				t.Errorf("logged %s, want the reason %q and no query", line, tc.reason)
			}
		})
	}
}

// A 400 that a handler of the leader writes is its verdict on the request.
func TestABadRequestOfTheLeaderIsRelayed(t *testing.T) {
	leader := newLeader(t, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no command", http.StatusBadRequest) })
	f := newForwarder(t, leader.URL, []Leadership{follower(leader.URL)}, nil)
	if rec := do(engine(f.Single(), nil), testRoute, `{}`, nil); rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != "no command" {
		t.Errorf("answered %d %s, want the 400 of the leader", rec.Code, rec.Body)
	}
}
