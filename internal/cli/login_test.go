package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const (
	loginRoute    = "/v1/accounts/signInWithPassword"
	exchangeRoute = "/v1/accounts/token/exchange"
)

// identityService is an identity service. It answers a route of answers with what is there,
// and the usual ones with a token. The function returns what it was asked: the method, the
// URI and the body of each request.
func identityService(t *testing.T, answers map[string]http.HandlerFunc) (srv *httptest.Server, asked func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		mu.Unlock()
		if answer := answers[r.URL.Path]; answer != nil {
			answer(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"idToken":"token-of-the-login","accessToken":"token-of-the-exchange"}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

// asTikti answers as the identity service does. A request with the API key of logIn in the
// header X-API-Key gets a token. One without it is refused, and so is one with key in its
// query, whatever its headers say.
func asTikti(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("key") || r.Header.Get("X-API-Key") != "secret-key" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"Invalid or missing API key"}`)
		return
	}
	_, _ = io.WriteString(w, `{"idToken":"token-of-the-login","accessToken":"token-of-the-exchange"}`)
}

// logIn logs in as somebody with an API key.
func logIn(t *testing.T, flags string) ended {
	t.Helper()
	done := shell{}.codeq(t, "auth login --no-prompt --email ops@example.com --password secret-password --iam-api-key secret-key "+flags)
	if shown := done.stdout + done.stderr; strings.Contains(shown, "secret-") || strings.Contains(shown, "token-of-") {
		t.Errorf("codeq auth login %s shows a secret:\n%s", flags, shown)
	}
	return done
}

// With the status 307 or 308 a client that follows a redirect sends the password again, to
// whoever is at the other address.
func TestTheLoginFollowsNoRedirect(t *testing.T) {
	withoutSettings(t)
	other, asked := identityService(t, nil)
	for name, tc := range map[string]struct {
		status   int
		from, to string
		flags    string // {service} is the address of the one that redirects
		advice   string
	}{
		"the service has moved": {
			http.StatusPermanentRedirect, loginRoute, other.URL + "/v2/signInWithPassword", "",
			"Set --iam-base-url or CODEQ_IAM_BASE_URL to " + other.URL + "/v2.",
		},
		"only the login has moved": {
			http.StatusTemporaryRedirect, loginRoute, other.URL + "/login", "",
			"If that is the right address, name it with --login-url.",
		},
		"a login of its own has moved": {
			http.StatusFound, "/login", other.URL + "/login", "--login-url {service}/login?key={{apiKey}}",
			"If that is the right address, name it with --login-url.",
		},
		"the exchange has moved": {
			http.StatusPermanentRedirect, exchangeRoute, other.URL + "/exchange", "",
			"If that is the right address, name it with --exchange-url.",
		},
		"the exchange has moved with its service": {
			http.StatusTemporaryRedirect, exchangeRoute, other.URL + "/v2/token/exchange", "",
			"Set --iam-base-url or CODEQ_IAM_BASE_URL to " + other.URL + "/v2.",
		},
	} {
		srv, _ := identityService(t, map[string]http.HandlerFunc{tc.from: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", strings.Replace(tc.to, "://", "://user:secret-user@", 1)+"?"+r.URL.RawQuery)
			w.WriteHeader(tc.status)
		}})
		what := "login"
		if tc.from == exchangeRoute {
			what = "token exchange"
		}
		want := fmt.Sprintf("[ERROR] %s failed (%d): the identity service redirects it to %s, and codeq follows no redirect\n%s\n", what, tc.status, tc.to, tc.advice)
		got := logIn(t, "--iam-base-url "+srv.URL+"/v1/accounts/ "+strings.ReplaceAll(tc.flags, "{service}", srv.URL))
		if got.status == 0 || got.stderr != want {
			t.Errorf("%s: %+v\nwant\n%s", name, got, want)
		}
	}
	if got := asked(); len(got) > 0 {
		t.Errorf("the other server was asked %q", got)
	}
}

// The body of the login is JSON whatever the password is, and the other settings of a
// login come from the flags. A profile keeps them.
func TestALoginAtAnotherService(t *testing.T) {
	withoutSettings(t)
	srv, asked := identityService(t, map[string]http.HandlerFunc{"/session": func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-App") != "codeq" || r.Header.Get("Content-Type") != "application/json; charset=utf-8" {
			w.WriteHeader(http.StatusBadRequest)
		}
		_, _ = io.WriteString(w, `{"data":{"jwt":"token-of-the-session"}}`)
	}})
	body := filepath.Join(t.TempDir(), "login.json")
	if err := os.WriteFile(body, []byte(`{"user":"{{email}}","pw":"{{password}}"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`auth login --no-prompt --email you@example.com --password a"b\c --no-exchange --login-url ` + srv.URL + `/session --method PUT ` +
			`--content-type 'application/json; charset=utf-8' --payload-file ` + body + ` --token-path data.jwt --header 'X-App: codeq'`,
		"auth login --no-prompt --email you@example.com --password p --no-exchange",
	} {
		if done := (shell{}).codeq(t, line); done.status != 0 {
			t.Errorf("codeq %s: %+v", line, done)
		}
	}
	want := []string{`PUT /session {"user":"you@example.com","pw":"a\"b\\c"}`, `PUT /session {"user":"you@example.com","pw":"p"}`}
	if got := asked(); !slices.Equal(got, want) {
		t.Errorf("the service got %q, want %q", got, want)
	}
	if cfg, _, err := loadConfig(); err != nil || cfg.Profiles["default"].ProducerToken != "token-of-the-session" {
		t.Errorf("the profile is %+v (%v)", cfg.Profiles["default"], err)
	}
}

// The usual login exchanges its token for one of codeQ. Both requests have the API key in a
// header, and no query.
func TestTheExchangeOfALogin(t *testing.T) {
	withoutSettings(t)
	srv, asked := identityService(t, map[string]http.HandlerFunc{loginRoute: asTikti, exchangeRoute: asTikti})
	for _, tc := range []struct{ flags, want, token string }{
		{"", `{"idToken":"token-of-the-login","audience":"codeq-producer"}`, "token-of-the-exchange"},
		{
			"--audience codeq-worker --tenant-id acme --scope codeq:claim --scope codeq:result",
			`{"idToken":"token-of-the-login","audience":"codeq-worker","tenantId":"acme","scopes":["codeq:claim","codeq:result"]}`, "token-of-the-exchange",
		},
		{"--no-exchange", "", "token-of-the-login"},
	} {
		before := len(asked())
		if done := logIn(t, "--save=false --iam-base-url "+srv.URL+"/v1/accounts "+tc.flags); done.status != 0 {
			t.Fatalf("with %q: %+v", tc.flags, done)
		}
		got := asked()[before:]
		want := []string{"POST " + loginRoute + ` {"email":"ops@example.com","password":"secret-password"}`}
		if tc.want != "" {
			want = append(want, "POST "+exchangeRoute+" "+tc.want)
		}
		if !slices.Equal(got, want) {
			t.Errorf("with %q the service got %q, want %q", tc.flags, got, want)
		}
		cfg, _, err := loadConfig()
		if p := cfg.Profiles["default"]; err != nil || p.Token != tc.token || p.Auth.Login.URLTemplate != "" {
			t.Errorf("with %q the profile is %+v (%v), want the token %q and no settings of the login", tc.flags, p, err, tc.token)
		}
	}
}

// A profile for another identity service has the API key where that service wants it. The
// value of a header takes {{apiKey}} and {{iamBaseUrl}} as a URL does, and has them as they
// are, where a body of JSON escapes them. The header of the usual routes goes to them alone,
// and not to a URL of a flag.
func TestAHeaderTakesTheAPIKey(t *testing.T) {
	withoutSettings(t)
	const key = `secret-"key"\of-a-service`
	var mu sync.Mutex
	var got []string
	keeps := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, fmt.Sprintf("%s %q %q %q", r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Service"), r.Header.Values("X-API-Key")))
		mu.Unlock()
		_, _ = io.WriteString(w, `{"idToken":"token-of-the-login","accessToken":"token-of-the-exchange"}`)
	}
	srv, asked := identityService(t, map[string]http.HandlerFunc{"/session": keeps, "/swap": keeps})
	base := srv.URL + "/v1/accounts"
	for _, flags := range []string{
		"--login-url " + srv.URL + "/session --header 'Authorization: Key {{apiKey}}' --header 'X-Service: {{iamBaseUrl}}' " +
			`--payload {"user":"{{email}}","key":"{{apiKey}}"} ` +
			"--exchange-url " + srv.URL + "/swap --exchange-header 'Authorization: Key {{apiKey}}' --exchange-header 'X-Service: {{iamBaseUrl}}'",
		"", // the profile has them
	} {
		line := "auth login --no-prompt --email ops@example.com --password secret-password --iam-base-url " + base + " --iam-api-key " + key + " " + flags
		if done := (shell{}).codeq(t, line); done.status != 0 || strings.Contains(done.stdout+done.stderr, "secret-") {
			t.Fatalf("codeq %s: %+v", line, done)
		}
	}
	header := fmt.Sprintf("%q %q []", "Key "+key, base)
	if want := []string{"/session " + header, "/swap " + header, "/session " + header, "/swap " + header}; !slices.Equal(got, want) {
		t.Errorf("the service got the headers\n%q\nwant\n%q", got, want)
	}
	if got, want := asked()[0], `POST /session {"user":"ops@example.com","key":"secret-\"key\"\\of-a-service"}`; got != want {
		t.Errorf("the service got the login\n%s\nwant\n%s", got, want)
	}
	cfg, _, err := loadConfig()
	if kept := cfg.Profiles["default"].Auth; err != nil || kept.Login.Headers["Authorization"] != "Key {{apiKey}}" ||
		kept.Exchange.Headers["Authorization"] != "Key {{apiKey}}" {
		t.Errorf("the profile keeps %+v (%v), want the headers as the flags have them", kept, err)
	}
}

// The identity service of a flag wins over the one of the environment, and that over the
// one of the profile, whose URLs move along. A login that has none asks, or says how to
// name one.
func TestTheIdentityServiceOfALogin(t *testing.T) {
	withoutSettings(t)
	const nowhere = "[ERROR] the address of the identity service is not set\n" +
		"Name it with --iam-base-url or CODEQ_IAM_BASE_URL, or keep it in the profile with codeq init.\n"
	if got := logIn(t, ""); got.status == 0 || got.stderr != nowhere {
		t.Errorf("without a service: %+v, want %s", got, nowhere)
	}

	saved, askedSaved := identityService(t, nil)
	variable, askedVariable := identityService(t, nil)
	flag, askedFlag := identityService(t, nil)
	asks := shell{stdin: saved.URL + "/v1/accounts\nyou@example.com\nsecret-password\n"}.codeq(t, "auth login")
	if want := "IAM Base URL: Email: Password: \n[OK] Logged in. Token stored for 'default'\n"; asks.status != 0 || asks.stdout != want {
		t.Errorf("a login that asks: %+v, want %q", asks, want)
	}
	for _, step := range []struct {
		when, env, flags string
		want             [3]int // the requests that the three services have got after it
	}{
		{"the profile", "", "--save=false", [3]int{4, 0, 0}},
		{"the environment", variable.URL + "/v1/accounts", "--save=false", [3]int{4, 2, 0}},
		{"a flag", variable.URL + "/v1/accounts", "--iam-base-url " + flag.URL + "/v1/accounts", [3]int{4, 2, 2}},
		{"the profile again, which keeps the one of the flag", "", "", [3]int{4, 2, 4}},
	} {
		t.Setenv("CODEQ_IAM_BASE_URL", step.env)
		done := logIn(t, step.flags)
		if got := [3]int{len(askedSaved()), len(askedVariable()), len(askedFlag())}; done.status != 0 || got != step.want {
			t.Errorf("%s: %+v, and the services of the profile, the environment and the flag have got %v requests, want %v", step.when, done, got, step.want)
		}
	}
}

// The question for the API key shows as much of the one in the profile as codeq auth show.
func TestInitShowsNoWholeSecret(t *testing.T) {
	withoutSettings(t)
	if done := (shell{}).codeq(t, "init --no-prompt --iam-api-key a-secret-key-of-the-service --producer-token a-secret-token-of-a-producer"); done.status != 0 {
		t.Fatal(done)
	}
	asked := shell{}.codeq(t, "init")
	if asked.status != 0 || strings.Contains(asked.stdout, "secret") || !strings.Contains(asked.stdout, "IAM API Key [a-se...vice]: ") {
		t.Errorf("codeq init printed %+v", asked)
	}
	cfg, _, err := loadConfig()
	if p := cfg.Profiles["default"]; err != nil || p.IAMAPIKey != "a-secret-key-of-the-service" || p.ProducerToken != "a-secret-token-of-a-producer" {
		t.Errorf("an empty answer has changed the profile to %+v (%v)", p, err)
	}
}
