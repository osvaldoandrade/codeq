package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// The help of a command ends up in an issue or in the log of a CI job. It must not
// show the secrets of the environment, and the commands have to use them all the same.
func TestTheHelpShowsNoSecretOfTheEnvironment(t *testing.T) {
	withoutSettings(t)
	t.Setenv("CODEQ_PRODUCER_TOKEN", "secret-of-the-producer")
	t.Setenv("CODEQ_WORKER_TOKEN", "secret-of-the-worker")
	t.Setenv("CODEQ_IAM_API_KEY", "secret-of-the-iam")
	root, _ := newRootCmd()
	shown := 0
	var visit func(cmd *cobra.Command)
	visit = func(cmd *cobra.Command) {
		shown++
		path := strings.Fields(cmd.CommandPath())[1:]
		if help := output(t, append(path, "--help")...); !strings.Contains(help, "Usage:") || strings.Contains(help, "secret-of") {
			t.Errorf("codeq %s --help printed\n%s", strings.Join(path, " "), help)
		}
		for _, sub := range cmd.Commands() {
			visit(sub)
		}
	}
	visit(root)
	if shown < 10 {
		t.Errorf("only %d commands were looked at", shown)
	}

	srv, seen := fakeServer(t, http.StatusOK, `{}`)
	for want, flags := range map[string][]string{
		"Bearer secret-of-the-producer": nil,
		"Bearer secret-of-the-worker":   {"--producer-token", ""},
	} {
		if err := execute(append([]string{"queue", "inspect", "e", "--base-url", srv.URL}, flags...)...); err != nil {
			t.Fatal(err)
		}
		if requests := seen(); requests[len(requests)-1].authorization != want {
			t.Errorf("with %q the server got %q, want %q", flags, requests[len(requests)-1].authorization, want)
		}
	}
}

// The API key of the identity service is part of its URL, which net/http repeats in
// its errors.
func TestAFailedLoginDoesNotShowTheAPIKey(t *testing.T) {
	withoutSettings(t)
	t.Setenv("CODEQ_IAM_API_KEY", "secret-of-the-iam")
	key := ""
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key = r.URL.Query().Get("key")
		_, _ = w.Write([]byte(`{"idToken":"id"}`))
	}))
	t.Cleanup(iam.Close)
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	for name, tc := range map[string]struct {
		flags []string
		says  string
	}{
		"the login finds nobody":    {[]string{"--iam-base-url", down.URL}, down.URL + ": dial tcp"},
		"the exchange finds nobody": {[]string{"--iam-base-url", iam.URL, "--exchange-url", down.URL + "/x?key={{apiKey}}"}, down.URL + ": dial tcp"},
		"the URL is none":           {[]string{"--iam-base-url", iam.URL, "--login-url", "http://127.0.0.1:port/{{apiKey}}"}, "invalid port"},
	} {
		err := execute(append([]string{"auth", "login", "--no-prompt", "--email", "ops@example.com", "--password", "pw"}, tc.flags...)...)
		if err == nil || !strings.Contains(err.Error(), tc.says) || strings.Contains(err.Error(), "secret-of") {
			t.Errorf("%s: %v, want %q without the key", name, err, tc.says)
		}
	}
	if key != "secret-of-the-iam" {
		t.Errorf("the identity service got the key %q", key)
	}
}
