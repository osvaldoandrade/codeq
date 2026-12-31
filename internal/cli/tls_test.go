package cli

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
)

// tlsServer is a codeQ server with a certificate of ca that asks its clients
// for one as auth says, and gives every request the same answer.
func tlsServer(t *testing.T, ca *pki.CA, auth tls.ClientAuthType, answer http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(answer)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{ca.Issue(t, "server").TLS(t)}, ClientAuth: auth, ClientCAs: ca.Pool(),
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func TestTheFlagsForAServerWithTLS(t *testing.T) {
	ca := pki.NewCA(t, "codeq")
	files := pki.Write(t, t.TempDir(), ca.Issue(t, "operator"), ca)
	other := pki.Write(t, t.TempDir(), ca.Issue(t, "other"), pki.NewCA(t, "other"))
	task := sends([]byte(`{"id":"t-1"}`))
	open, closed := tlsServer(t, ca, tls.NoClientCert, task), tlsServer(t, ca, tls.RequireAndVerifyClientCert, task)
	for name, tc := range map[string]struct {
		server *httptest.Server
		flags  []string
		want   string // part of the error, empty for an answer
	}{
		"the CA of the server":             {open, []string{"--ca-cert", files.CA}, ""},
		"another CA":                       {open, []string{"--ca-cert", other.CA}, "certificate"},
		"the CAs of the system":            {open, nil, "certificate"},
		"insecure":                         {open, []string{"--insecure"}, ""},
		"insecure and another CA":          {open, []string{"--insecure", "--ca-cert", other.CA}, ""},
		"a certificate of the client":      {closed, []string{"--ca-cert", files.CA, "--client-cert", files.Cert, "--client-key", files.Key}, ""},
		"no certificate for one that asks": {closed, []string{"--ca-cert", files.CA}, "certificate required"},
		"a certificate without its key":    {open, []string{"--ca-cert", files.CA, "--client-cert", files.Cert}, "go together"},
		"the key of another certificate":   {open, []string{"--ca-cert", files.CA, "--client-cert", files.Cert, "--client-key", other.Key}, "--client-cert and --client-key: "},
		"a CA file that is not there":      {open, []string{"--ca-cert", filepath.Join(t.TempDir(), "ca.crt")}, "--ca-cert: open "},
		"a CA file without a certificate":  {open, []string{"--ca-cert", files.Key}, "holds no certificate"},
	} {
		for _, command := range [][]string{
			{"task", "get", "t-1"}, {"task", "create", "--event", "e", "--payload", "{}"}, {"queue", "inspect", "e"},
		} {
			args := append(append(command, "--base-url", tc.server.URL, "--producer-token", "tok"), tc.flags...)
			if err := run(t, args...); tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("%s: codeq %s = %v, want %q", name, strings.Join(command[:2], " "), err, tc.want)
			}
		}
	}
}

// roundTrip is a transport that is a function.
type roundTrip func(r *http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// net/http can notice that it cannot write to a connection before it has read why the
// server has ended that. The reason has to come out all the same, and only for a server
// that has refused the connection: another one can have done what it was asked for.
func TestTheReasonOfARefusedConnection(t *testing.T) {
	ca := pki.NewCA(t, "codeq")
	srv := tlsServer(t, ca, tls.RequireAndVerifyClientCert, sends([]byte(`{"id":"t-1"}`)))
	const said = "remote error: tls: certificate required"
	unwritten := &net.OpError{Op: "write", Err: syscall.EPIPE}
	// What net/http returns when it has read the refusal before it sends the request.
	readFirst := fmt.Errorf("readLoopPeekFailLocked: %w", &net.OpError{Op: "remote error", Err: errors.New("tls: certificate required")})
	for name, tc := range map[string]struct {
		insecure, reused bool
		err              error
		refused          bool
	}{
		"the write fails":                   {err: unwritten, refused: true},
		"the connection is closed":          {err: fmt.Errorf("http: %w", net.ErrClosed), refused: true},
		"the refusal is read first":         {err: readFirst, refused: true},
		"the server has taken it before":    {err: unwritten, reused: true},
		"there is no TLS":                   {err: unwritten, insecure: true},
		"it is not about the connection":    {err: context.Canceled},
		"the server did not answer in time": {err: &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}},
	} {
		transport := outspoken{roundTrip(func(r *http.Request) (*http.Response, error) {
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				return nil, err
			}
			t.Cleanup(func() { _ = conn.Close() })
			if !tc.insecure {
				secure := tls.Client(conn, &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: ca.Pool(), ServerName: "127.0.0.1"})
				if err := secure.Handshake(); err != nil {
					return nil, err
				}
				conn = secure
			}
			httptrace.ContextClientTrace(r.Context()).GotConn(httptrace.GotConnInfo{Conn: conn, Reused: tc.reused})
			return nil, tc.err
		})}
		resp, err := transport.RoundTrip(httptest.NewRequest(http.MethodGet, srv.URL, nil))
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("%s: there is an answer", name)
		}
		if _, refused := errors.AsType[*turnedAway](err); refused != tc.refused {
			t.Errorf("%s: %v, refused is %v", name, err, refused)
		}
		// The reason is what the server said, and nothing that net/http says about how it
		// came to know.
		if !tc.refused && !errors.Is(err, tc.err) || tc.refused && err.Error() != said {
			t.Errorf("%s: %v", name, err)
		}
	}

	// So the outcome of a change is known: there is none. The text is the server and what
	// that said. Whether net/http reads the refusal before it sends the request or finds
	// out as it writes is a matter of timing, for each try of the command, and the text is
	// the same in both.
	//
	// A third timing takes the reason away, and the test goes on to the next try then.
	// The server ends the connection before it has read all that the client sent, so its
	// machine resets the connection, and on Linux a reset discards what the client has
	// not read yet. The command line knows only that it could not write. It does not say
	// that the server has refused the request when it cannot show that for every
	// connection of the call, so it says that nobody knows the outcome, with the reason
	// of the last connection. On a machine with Linux that is one or two tries of a
	// hundred.
	want := srv.URL + ": " + said + "\n" +
		"The server has refused the connection. If it asks for a certificate, name yours with --client-cert and --client-key."
	var err error
	for range 20 {
		err = run(t, "task", "create", "--event", "e", "--payload", "{}", "--base-url", srv.URL, "--producer-token", "tok", "--insecure")
		if err == nil || !strings.HasPrefix(err.Error(), "outcome_unknown: "+srv.URL+": ") {
			break
		}
	}
	if err == nil || err.Error() != want {
		t.Errorf("codeq task create: %v\nwant\n%s", err, want)
	}
	if _, refused := errors.AsType[*turnedAway](err); !refused {
		t.Fatalf("codeq task create: %v, want a connection that the server has refused", err)
	}
}

// codeq init keeps the settings with the profile, and the commands that
// follow need no flags. The environment wins over the profile and a flag over
// both.
func TestAProfileKeepsItsTLSSettings(t *testing.T) {
	ca := pki.NewCA(t, "codeq")
	dir := t.TempDir()
	files := pki.Write(t, dir, ca.Issue(t, "operator"), ca)
	other := pki.Write(t, t.TempDir(), ca.Issue(t, "other"), pki.NewCA(t, "other"))
	srv := tlsServer(t, ca, tls.RequireAndVerifyClientCert, sends([]byte(`{}`)))

	withoutSettings(t)
	t.Chdir(dir)
	expect := func(when, want string, args ...string) {
		t.Helper()
		if err := execute(args...); want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", when, err, want)
		}
	}
	expect("init", "", "init", "--no-prompt", "--base-url", srv.URL, "--producer-token", "tok",
		"--ca-cert", filepath.Base(files.CA), "--client-cert", filepath.Base(files.Cert), "--client-key", filepath.Base(files.Key))
	t.Chdir(t.TempDir())
	expect("in another directory", "", "queue", "inspect", "e")
	expect("a flag", "certificate", "queue", "inspect", "e", "--ca-cert", other.CA)
	t.Setenv("CODEQ_CA_CERT", other.CA)
	expect("the environment", "certificate", "queue", "inspect", "e")
	expect("a flag over the environment", "", "queue", "inspect", "e", "--ca-cert", files.CA)
	t.Setenv("CODEQ_INSECURE", "true")
	expect("insecure from the environment", "", "queue", "inspect", "e")
	expect("insecure taken back by a flag", "certificate", "queue", "inspect", "e", "--insecure=false")
	t.Setenv("CODEQ_CA_CERT", "")
	t.Setenv("CODEQ_INSECURE", "")

	// A later init changes what it is told to and keeps the rest.
	expect("init again", "", "init", "--no-prompt", "--insecure", "--client-cert", "", "--client-key", "")
	expect("without the certificate", "certificate required", "queue", "inspect", "e")
	cfg, path, err := loadConfig()
	want := tlsSettings{CACert: cfg.Profiles["default"].TLS.CACert, Insecure: true}
	if err != nil || cfg.Profiles["default"].TLS != want || filepath.Base(want.CACert) != "ca.crt" || !filepath.IsAbs(want.CACert) {
		t.Errorf("the profile has %+v (%v), want %+v", cfg.Profiles["default"].TLS, err, want)
	}
	// A profile that never had one of the settings does not mention them.
	if err := saveConfig(cliConfig{Profiles: map[string]profile{"plain": {}}}, path); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || strings.Contains(string(data), "tls:") {
		t.Errorf("the file of a plain profile is %s (%v)", data, err)
	}
}
