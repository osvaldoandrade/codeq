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

// The API key of the identity service is in a header of a request, or where a profile puts
// it, which can be the URL. net/http repeats the URL in its errors.
func TestAFailedLoginDoesNotShowTheAPIKey(t *testing.T) {
	withoutSettings(t)
	t.Setenv("CODEQ_IAM_API_KEY", "secret-of-the-iam")
	var key, query string
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, query = r.Header.Get("X-API-Key"), r.URL.RawQuery
		_, _ = w.Write([]byte(`{"idToken":"id"}`))
	}))
	t.Cleanup(iam.Close)
	refuses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("Invalid or missing API key"))
	}))
	t.Cleanup(refuses.Close)
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	for name, tc := range map[string]struct {
		flags []string
		says  string
	}{
		"the login finds nobody":    {[]string{"--iam-base-url", down.URL}, down.URL + ": dial tcp"},
		"the exchange finds nobody": {[]string{"--iam-base-url", iam.URL, "--exchange-url", down.URL + "/x?key={{apiKey}}"}, down.URL + ": dial tcp"},
		"the URL is none":           {[]string{"--iam-base-url", iam.URL, "--login-url", "http://127.0.0.1:port/{{apiKey}}"}, "invalid port"},
		"the service refuses":       {[]string{"--iam-base-url", refuses.URL}, "login failed (401): Invalid or missing API key"},
		"a header names what there is not": {
			[]string{"--iam-base-url", refuses.URL, "--header", "X-Key: {{apiKey}}{{key}}"}, `header X-Key: template: tpl:1: function "key" not defined`,
		},
		"the key is no value of a header": {
			[]string{"--iam-base-url", refuses.URL, "--iam-api-key", "secret-of\nthe-iam"}, refuses.URL + `: net/http: invalid header field value for "X-Api-Key"`,
		},
	} {
		err := execute(append([]string{"auth", "login", "--no-prompt", "--email", "ops@example.com", "--password", "pw"}, tc.flags...)...)
		if err == nil || !strings.Contains(err.Error(), tc.says) || strings.Contains(err.Error(), "secret-of") {
			t.Errorf("%s: %v, want %q without the key", name, err, tc.says)
		}
	}
	if key != "secret-of-the-iam" || query != "" {
		t.Errorf("the identity service got the key %q in the header and the query %q", key, query)
	}
}

// codeq auth show says where the API key goes, and shows a part of the key alone. A key
// that somebody has put in a URL or in a header itself, where the usual ones have
// {{apiKey}}, is not shown, and neither is any other value of a header that is more than
// such a name.
func TestTheDescriptionOfAProfileDoesNotShowTheAPIKey(t *testing.T) {
	withoutSettings(t)
	srv, _ := identityService(t, nil)
	base := srv.URL + "/v1/accounts"
	for _, step := range []struct {
		flags string
		want  []string
	}{
		{"--iam-base-url " + base, []string{
			"• API Key:  secr...-key\n",
			"• Login URL: " + base + "/signInWithPassword\n", "• Login Headers: X-API-Key: {{apiKey}}\n",
			"• Exchange URL: " + base + "/token/exchange\n", "• Exchange Headers: X-API-Key: {{apiKey}}\n",
		}},
		{
			"--login-url " + base + "/signInWithPassword?key=secret-key&v={{apiKey}} --header 'X-API-Key: secret-key' --header 'X-App: codeq' " +
				"--exchange-header 'Authorization: Key secret-key' --exchange-header 'X-Key: {{apiKey}}secret-key'",
			[]string{
				"• Login URL: " + base + "/signInWithPassword?key=****&v={{apiKey}}\n", "• Login Headers: X-API-Key: ****, X-App: ****\n",
				"• Exchange URL: " + base + "/token/exchange\n", "• Exchange Headers: Authorization: ****, X-API-Key: {{apiKey}}, X-Key: ****\n",
			},
		},
	} {
		if done := logIn(t, step.flags); done.status != 0 {
			t.Fatalf("with %q: %+v", step.flags, done)
		}
		for _, format := range []string{"", " -o json", " -o yaml", " -o table"} {
			shown := shell{}.codeq(t, "auth show"+format)
			if shown.status != 0 || strings.Contains(shown.stdout+shown.stderr, "secret-key") {
				t.Errorf("after a login with %q codeq auth show%s shows the key:\n%+v", step.flags, format, shown)
			}
			for _, line := range step.want {
				if format == "" && !strings.Contains(shown.stdout, line) {
					t.Errorf("after a login with %q codeq auth show printed\n%swithout %q", step.flags, shown.stdout, line)
				}
			}
		}
	}
}
