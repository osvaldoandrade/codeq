package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// recordedRequest is what the fake codeQ server saw.
type recordedRequest struct {
	method, path, authorization, role string
	body                              map[string]any
	raw                               string
}

// fakeServer answers every request with status and reply and records it.
func fakeServer(t *testing.T, status int, reply string) (*httptest.Server, func() []recordedRequest) {
	t.Helper()
	var mu sync.Mutex
	var seen []recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		seen = append(seen, recordedRequest{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Role"), body, string(raw)})
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recordedRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedRequest(nil), seen...)
	}
}

// run executes the CLI with args in an environment that has no saved profile
// and no CODEQ_* variables, so only the flags decide the behavior.
func run(t *testing.T, args ...string) error {
	t.Helper()
	withoutSettings(t)
	return execute(args...)
}

// withoutSettings leaves the test an environment without variables and a directory
// without a profile.
func withoutSettings(t *testing.T) {
	t.Helper()
	t.Setenv("CODEQ_CONFIG_DIR", t.TempDir())
	for _, name := range []string{
		"CODEQ_BASE_URL", "CODEQ_PRODUCER_TOKEN", "CODEQ_WORKER_TOKEN", "CODEQ_ADMIN", "CODEQ_PROFILE",
		"CODEQ_CA_CERT", "CODEQ_CLIENT_CERT", "CODEQ_CLIENT_KEY", "CODEQ_INSECURE",
		"CODEQ_IAM_BASE_URL", "CODEQ_IAM_API_KEY",
	} {
		t.Setenv(name, "")
	}
}

// execute runs the CLI with args in the environment of the test.
func execute(args ...string) error {
	root, _ := newRootCmd()
	root.SetArgs(args)
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	return root.Execute()
}

func TestTaskCreateSendsTheTaskAsTheProducer(t *testing.T) {
	srv, seen := fakeServer(t, http.StatusAccepted, `{"id":"task-1","status":"PENDING"}`)
	err := run(t, "task", "create", "--base-url", srv.URL, "--producer-token", "tok", "--admin=false",
		"--event", "render_video", "--payload", `{"jobId":500}`, "--priority", "7",
		"--webhook", "https://hooks.example/x", "--max-attempts", "3", "--idempotency-key", "k1", "--delay-seconds", "30",
		"--concurrency-key", "customer-7", "--concurrency-limit", "2")
	if err != nil {
		t.Fatalf("task create: %v", err)
	}
	requests := seen()
	if len(requests) != 1 {
		t.Fatalf("server saw %d requests, want 1", len(requests))
	}
	got := requests[0]
	if got.method != http.MethodPost || got.path != "/v1/codeq/tasks" {
		t.Errorf("request = %s %s", got.method, got.path)
	}
	if got.authorization != "Bearer tok" {
		t.Errorf("Authorization = %q", got.authorization)
	}
	if got.role != "" {
		t.Errorf("X-Role = %q, want it absent when --admin=false", got.role)
	}
	want := map[string]any{"command": "render_video", "priority": float64(7), "webhook": "https://hooks.example/x", "maxAttempts": float64(3), "idempotencyKey": "k1", "delaySeconds": float64(30), "concurrencyKey": "customer-7", "concurrencyLimit": float64(2)}
	for key, value := range want {
		if got.body[key] != value {
			t.Errorf("body[%q] = %v, want %v", key, got.body[key], value)
		}
	}
	if payload, _ := got.body["payload"].(map[string]any); payload["jobId"] != float64(500) {
		t.Errorf("payload = %v, want the JSON object, not a string", got.body["payload"])
	}
}

// A float64 would send 1234567890123456800 and 1.1.
func TestTaskCreateSendsEveryDigitOfThePayload(t *testing.T) {
	srv, seen := fakeServer(t, http.StatusAccepted, `{"id":"task-1","status":"PENDING"}`)
	const payload = `{"order":1234567890123456789,"price":1.10}`
	if err := run(t, "task", "create", "--base-url", srv.URL, "--producer-token", "tok", "--event", "e", "--payload", payload); err != nil {
		t.Fatalf("task create: %v", err)
	}
	if requests := seen(); len(requests) != 1 || !strings.Contains(requests[0].raw, `"payload":`+payload) {
		t.Errorf("the server got %+v, want the payload %s", requests, payload)
	}
}

// A flag that nobody gave is not in the request. A limit that is not valid is, so
// that the server says what is wrong with it.
func TestTaskCreateSendsTheConcurrencyFieldsAsTheyWereGiven(t *testing.T) {
	srv, seen := fakeServer(t, http.StatusAccepted, `{"id":"task-1","status":"PENDING"}`)
	create := []string{"task", "create", "--base-url", srv.URL, "--producer-token", "tok", "--event", "e", "--payload", "{}"}
	for _, flags := range [][]string{nil, {"--concurrency-key", "a"}, {"--concurrency-limit", "-1"}} {
		if err := run(t, append(create, flags...)...); err != nil {
			t.Fatalf("task create %v: %v", flags, err)
		}
	}
	requests := seen()
	if len(requests) != 3 {
		t.Fatalf("server saw %d requests, want 3", len(requests))
	}
	for i, want := range []struct{ key, limit any }{{nil, nil}, {"a", nil}, {nil, -1.0}} {
		if got := requests[i].body; got["concurrencyKey"] != want.key || got["concurrencyLimit"] != want.limit {
			t.Errorf("request %d has %v and %v, want %v and %v", i, got["concurrencyKey"], got["concurrencyLimit"], want.key, want.limit)
		}
	}
}

func TestTaskCreateRejectsBadInputBeforeCallingTheServer(t *testing.T) {
	srv, seen := fakeServer(t, http.StatusAccepted, `{}`)
	cases := map[string][]string{
		"missing event":    {"--payload", `{}`},
		"missing payload":  {"--event", "e"},
		"payload not JSON": {"--event", "e", "--payload", "{not json"},
	}
	for name, flags := range cases {
		args := append([]string{"task", "create", "--base-url", srv.URL, "--producer-token", "tok"}, flags...)
		if err := run(t, args...); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if n := len(seen()); n != 0 {
		t.Errorf("the server received %d requests for invalid input, want 0", n)
	}
}

func TestCommandsSurfaceServerErrors(t *testing.T) {
	srv, _ := fakeServer(t, http.StatusConflict, `{"error":"idempotency_conflict"}`)
	err := run(t, "task", "create", "--base-url", srv.URL, "--producer-token", "tok", "--event", "e", "--payload", `{}`)
	if err == nil || !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), "idempotency_conflict") {
		t.Fatalf("error = %v, want the status and the server's message", err)
	}
}

func TestQueueInspectEscapesTheNameAndFallsBackToTheWorkerToken(t *testing.T) {
	srv, seen := fakeServer(t, http.StatusOK, `{"command":"a b/c"}`)
	if err := run(t, "queue", "inspect", "a b/c", "--base-url", srv.URL, "--producer-token", "", "--worker-token", "wtok"); err != nil {
		t.Fatalf("queue inspect: %v", err)
	}
	got := seen()[0]
	if got.method != http.MethodGet || got.path != "/v1/codeq/admin/queues/a b/c" {
		t.Errorf("request = %s %q", got.method, got.path)
	}
	if got.authorization != "Bearer wtok" {
		t.Errorf("Authorization = %q, want the worker token when no producer token is set", got.authorization)
	}
}

func TestQueueInspectSendsTheAdminRoleOnlyWhenAsked(t *testing.T) {
	srv, seen := fakeServer(t, http.StatusOK, `{"ready":3,"delayed":1,"inProgress":2,"dlq":0}`)
	if err := run(t, "queue", "inspect", "render_video", "--base-url", srv.URL, "--producer-token", "tok", "--admin"); err != nil {
		t.Fatalf("queue inspect: %v", err)
	}
	got := seen()[0]
	if got.path != "/v1/codeq/admin/queues/render_video" || got.role != "ADMIN" {
		t.Errorf("request path=%q role=%q", got.path, got.role)
	}
}

func TestCommandsRequireAToken(t *testing.T) {
	srv, seen := fakeServer(t, http.StatusOK, `{}`)
	err := run(t, "queue", "inspect", "e", "--base-url", srv.URL, "--producer-token", "", "--worker-token", "")
	if err == nil || !strings.Contains(err.Error(), "token is required") {
		t.Fatalf("error = %v, want a missing-token error", err)
	}
	if len(seen()) != 0 {
		t.Error("no request may be sent without a token")
	}
}

// The shell completes the values of a flag that takes only a few, and a file for the others.
func TestCompletion(t *testing.T) {
	withoutSettings(t)
	const nothingElse, files = ":4\n", ":0\n"
	for line, want := range map[string]string{
		"task list render_video --state ''":   "ready\ndelayed\ninProgress\ndlq\ncompleted\nfailed\ncancelled\n" + nothingElse,
		"queue purge render_video --state ''": "ready\ndelayed\ndlq\n" + nothingElse,
		"callback list --state ''":            "failed\npending\n" + nothingElse,
		"worker start --ack ''":               "abandon\ncomplete\nnack\nnone\n" + nothingElse,
		"install --target ''":                 "docker\nkubernetes\n" + nothingElse,
		"install --size ''":                   "dev\nsmall\nmedium\nlarge\n" + nothingElse,
		"task get order-7 -o ''":              "json\nyaml\ntable\n" + nothingElse,
		"admin backup -o ''":                  files,
		"topic apply render_video -f ''":      files,
	} {
		if done := (shell{}).codeq(t, "__complete "+line); done.status != 0 || done.stdout != want {
			t.Errorf("codeq %s is completed with %+v, want %q", line, done, want)
		}
	}
	for _, name := range []string{"bash", "zsh", "fish", "powershell"} {
		if done := (shell{}).codeq(t, "completion "+name); done.status != 0 || !strings.Contains(done.stdout, "__complete") {
			t.Errorf("codeq completion %s: %+v", name, done)
		}
	}
}

func TestConfigRoundTripIsPrivateToTheUser(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEQ_CONFIG_DIR", dir)

	empty, path, err := loadConfig()
	if err != nil || path != filepath.Join(dir, "config.yaml") || empty.Profiles == nil {
		t.Fatalf("loadConfig without a file = %+v, %q, %v", empty, path, err)
	}

	cfg := cliConfig{CurrentProfile: "prod", Profiles: map[string]profile{"prod": {BaseURL: "https://codeq.example"}}}
	if err := saveConfig(cfg, path); err != nil {
		t.Fatalf("saveConfig: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("config file mode = %o, want 600: it holds tokens", perm)
	}
	loaded, _, err := loadConfig()
	if err != nil || loaded.CurrentProfile != "prod" || loaded.Profiles["prod"].BaseURL != "https://codeq.example" {
		t.Fatalf("loaded = %+v, %v", loaded, err)
	}

	if err := os.WriteFile(path, []byte(":\tnot yaml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadConfig(); err == nil {
		t.Error("a corrupt config file must be an error, not an empty config")
	}
}

// A profile keeps the tokens that codeq auth set gives it. codeq auth show prints a part of
// each, and codeq auth clear takes them away.
func TestAProfileKeepsItsTokens(t *testing.T) {
	withoutSettings(t)
	shown := func() shownProfile {
		t.Helper()
		done := shell{}.codeq(t, "auth show -o json")
		var p shownProfile
		if err := json.Unmarshal([]byte(done.stdout), &p); done.status != 0 || err != nil {
			t.Fatalf("codeq auth show printed %+v (%v)", done, err)
		}
		return p
	}
	if done := (shell{}).codeq(t, "auth set"); done.status != 1 || !strings.Contains(done.stderr, "provide --producer-token and/or --worker-token (or --admin)") {
		t.Errorf("codeq auth set without a token: %+v", done)
	}
	for _, step := range []struct {
		command, said string
		want          shownProfile
	}{
		{"auth set --admin", "[OK] Credentials updated for 'default'\n", shownProfile{Admin: true}},
		{
			"auth set --producer-token a-token-of-a-producer", "[OK] Credentials updated for 'default'\n",
			shownProfile{ProducerToken: "a-to...ucer", WorkerToken: "a-to...ucer", Admin: true},
		},
		{
			"auth set --worker-token a-token-of-a-worker", "[OK] Credentials updated for 'default'\n",
			shownProfile{ProducerToken: "a-to...ucer", WorkerToken: "a-to...rker", Admin: true},
		},
		{"auth clear --worker", "[OK] Tokens cleared for 'default'\n", shownProfile{ProducerToken: "a-to...ucer", Admin: true}},
		{"auth clear", "[OK] Tokens cleared for 'default'\n", shownProfile{Admin: true}},
	} {
		if done := (shell{}).codeq(t, step.command); done.status != 0 || done.stdout != step.said {
			t.Fatalf("codeq %s: %+v", step.command, done)
		}
		step.want.Profile = "default"
		if got := shown(); got != step.want {
			t.Errorf("after codeq %s the profile is\n%+v\nwant\n%+v", step.command, got, step.want)
		}
	}
	// As lines, with the token that the commands use.
	if done := (shell{}).codeq(t, "auth set --producer-token a-token-of-a-producer --profile other"); done.status != 0 {
		t.Fatal(done)
	}
	lines := shell{}.codeq(t, "auth show")
	for _, line := range []string{"codeq Profile: other\n", "• Base URL: <unset>\n", "• Token:    a-to...ucer\n", "• Admin:    false\n"} {
		if !strings.Contains(lines.stdout, line) {
			t.Errorf("codeq auth show printed\n%swithout %q", lines.stdout, line)
		}
	}
}
