package cli

import (
	"crypto/tls"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
)

// tlsServer is a codeQ server with a certificate of ca that asks its clients
// for one as auth says.
func tlsServer(t *testing.T, ca *pki.CA, auth tls.ClientAuthType) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) }))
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
	open, closed := tlsServer(t, ca, tls.NoClientCert), tlsServer(t, ca, tls.RequireAndVerifyClientCert)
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

// codeq init keeps the settings with the profile, and the commands that
// follow need no flags. The environment wins over the profile and a flag over
// both.
func TestAProfileKeepsItsTLSSettings(t *testing.T) {
	ca := pki.NewCA(t, "codeq")
	dir := t.TempDir()
	files := pki.Write(t, dir, ca.Issue(t, "operator"), ca)
	other := pki.Write(t, t.TempDir(), ca.Issue(t, "other"), pki.NewCA(t, "other"))
	srv := tlsServer(t, ca, tls.RequireAndVerifyClientCert)

	if err := run(t, "version"); err != nil { // leaves an environment without variables and a directory without a profile
		t.Fatal(err)
	}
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
