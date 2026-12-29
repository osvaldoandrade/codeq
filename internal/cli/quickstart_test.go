package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"

	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/server"
)

// quickStartToken is the token the README gives for both roles.
const quickStartToken = "dev-token"

// quickStartCalls returns the curl commands of the quick start in the README,
// each as its words, in the order a reader runs them.
func quickStartCalls(t *testing.T) [][]string {
	t.Helper()
	data, err := os.ReadFile(shipped.Path("README.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(data), "\n## Quick start\n")
	section, _, _ = strings.Cut(section, "\n### ")
	if !strings.Contains(section, "`"+quickStartToken+"`") {
		t.Errorf("the quick start does not say that the token is %s", quickStartToken)
	}
	return curlCalls(section)
}

// curlCalls returns the curl commands in the examples of text, each as its
// words.
func curlCalls(text string) [][]string {
	var calls [][]string
	for block := range strings.SplitSeq(text, "```bash\n") {
		command, _, _ := strings.Cut(block, "```")
		if strings.HasPrefix(command, "curl -X POST http://localhost:8080/") {
			calls = append(calls, shellWords(command))
		}
	}
	return calls
}

// shellWords splits a command as the shell does, for what the README uses of
// it: single quotes, and a backslash that continues a line.
func shellWords(command string) []string {
	var words []string
	var word strings.Builder
	quoted, started := false, false
	for _, r := range strings.ReplaceAll(command, "\\\n", " ") + " " {
		switch {
		case r == '\'':
			quoted, started = !quoted, true
		case unicode.IsSpace(r) && !quoted:
			if started {
				words = append(words, word.String())
			}
			word.Reset()
			started = false
		default:
			word.WriteRune(r)
			started = true
		}
	}
	return words
}

// curl does what the curl command words asks for, against the server at url
// and with the task id in the place of <id>.
func curl(t *testing.T, client *http.Client, words []string, url, id string) (status int, answer map[string]any) {
	t.Helper()
	status, answer, err := send(client, curlRequest(t, words, url, id))
	if err != nil {
		t.Fatalf("%q: %v", words, err)
	}
	return status, answer
}

// curlRequest is the request that curl sends.
func curlRequest(t *testing.T, words []string, url, id string) *http.Request {
	t.Helper()
	var method, target, body string
	headers := http.Header{}
	for i := 1; i < len(words); i++ {
		switch words[i] {
		case "-X":
			i++
			method = words[i]
		case "-H":
			i++
			name, value, _ := strings.Cut(words[i], ": ")
			headers.Set(name, strings.NewReplacer("<producer-token>", quickStartToken, "<worker-token>", quickStartToken).Replace(value))
		case "-d":
			i++
			body = words[i]
		default:
			target = strings.NewReplacer("http://localhost:8080", url, "<id>", id).Replace(words[i])
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if err != nil {
		t.Fatalf("%q: %v", words, err)
	}
	req.Header = headers
	return req
}

// send returns the answer to req. Any goroutine may call it.
func send(client *http.Client, req *http.Request) (status int, answer map[string]any, err error) {
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err == nil && len(raw) > 0 {
		if err = json.Unmarshal(raw, &answer); err != nil {
			err = fmt.Errorf("the answer is %s: %w", raw, err)
		}
	}
	return resp.StatusCode, answer, err
}

// serveStack runs a server with the environment env, which is the one of a
// container, except for what a test cannot share: the port, the directories,
// the trace collector, and the guard that refuses tasks when the disk is
// nearly full.
func serveStack(t *testing.T, client *http.Client, env map[string]string) (url string) {
	t.Helper()
	for name, value := range env {
		t.Setenv(name, value)
	}
	t.Setenv("PERSISTENCE_CONFIG", `{"path":`+strconv.Quote(filepath.Join(t.TempDir(), "pebble"))+`}`)
	t.Setenv("LOCAL_ARTIFACTS_DIR", t.TempDir())
	t.Setenv("STORAGE_RESERVE_BYTES", "0")
	t.Setenv("STORAGE_ADMISSION_MAX_USED_FRACTION", "1")
	t.Setenv("TRACING_ENABLED", "false")
	for attempt := 1; ; attempt++ {
		free, err := ports.Free(1)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("PORT", strconv.Itoa(free[0]))
		url = "http://127.0.0.1:" + strconv.Itoa(free[0])
		ctx, cancel := context.WithCancel(context.Background())
		ended := make(chan error, 1)
		go func() { ended <- server.Run(ctx) }()
		var failed error
		up := wait.Poll(30*time.Second, func() bool {
			select {
			case failed = <-ended:
				return true
			default:
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/livez", http.NoBody)
			if err != nil {
				return false
			}
			resp, err := client.Do(req)
			if err != nil {
				return false
			}
			return resp.Body.Close() == nil && resp.StatusCode == http.StatusOK
		})
		if up && failed == nil {
			t.Cleanup(func() {
				cancel()
				if err := <-ended; err != nil {
					t.Errorf("the server returned %v when it was stopped", err)
				}
			})
			return url
		}
		cancel()
		if !errors.Is(failed, syscall.EADDRINUSE) || attempt == 5 {
			t.Fatalf("the server did not start: %v", failed)
		}
	}
}

// The quick start is the first thing a reader tries. It has to hand a task to
// the worker and take it to its end in every stack a reader may have started.
func TestTheQuickStartOfTheREADMEDeliversATask(t *testing.T) {
	compose := func(vars map[string]string) map[string]string {
		data, err := os.ReadFile(shipped.Path("deploy", "docker-compose", "local-dev", "compose.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		return shipped.Compose(t, string(data), "codeq", vars)
	}
	example, err := os.ReadFile(shipped.Path(".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	// What the README tells the reader to run, without --execute.
	files := bundle(t, nil, "compose.yaml", ".env")
	stacks := map[string]map[string]string{
		"codeq install":               shipped.Compose(t, files[0], "codeq", shipped.DotEnv(files[1])),
		"local-dev":                   compose(nil),
		"local-dev with .env.example": compose(shipped.DotEnv(string(example))),
	}
	calls := quickStartCalls(t)
	if len(calls) != 4 {
		t.Fatalf("found %d calls in the quick start, want create, claim, progress and result: %q", len(calls), calls)
	}
	for name, env := range stacks {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{}}
			t.Cleanup(client.CloseIdleConnections)
			url := serveStack(t, client, env)

			status, created := curl(t, client, calls[0], url, "")
			id, _ := created["id"].(string)
			if status != http.StatusAccepted || id == "" {
				t.Fatalf("create: status %d, %v", status, created)
			}
			status, claimed := curl(t, client, calls[1], url, id)
			if status != http.StatusOK || claimed["id"] != id {
				t.Fatalf("claim: status %d, %v; want task %s", status, claimed, id)
			}
			for _, call := range calls[2:] {
				if status, answer := curl(t, client, call, url, id); status != http.StatusOK {
					t.Errorf("%q: status %d, %v", call, status, answer)
				}
			}
		})
	}
}

// v0.8.0 links from the routes of worker subscriptions to a page that says what a
// worker does instead. The claim it shows has to get the task it shows.
func TestTheClaimOnTheSubscriptionsPageGetsTheTask(t *testing.T) {
	page, err := os.ReadFile(shipped.Path("docs", "worker-subscriptions.md"))
	if err != nil {
		t.Fatal(err)
	}
	calls := curlCalls(string(page))
	if len(calls) != 2 {
		t.Fatalf("found %d calls on the page, want a claim and a create: %q", len(calls), calls)
	}
	files := bundle(t, nil, "compose.yaml", ".env")
	client := &http.Client{Timeout: time.Minute, Transport: &http.Transport{}}
	t.Cleanup(client.CloseIdleConnections)
	url := serveStack(t, client, shipped.Compose(t, files[0], "codeq", shipped.DotEnv(files[1])))

	type answer struct {
		status int
		body   map[string]any
		err    error
	}
	claim, claimed := curlRequest(t, calls[0], url, ""), make(chan answer, 1)
	go func() {
		status, body, err := send(client, claim)
		claimed <- answer{status, body, err}
	}()
	status, created := curl(t, client, calls[1], url, "")
	if status != http.StatusAccepted {
		t.Fatalf("create: status %d, %v", status, created)
	}
	if got := <-claimed; got.err != nil || got.status != http.StatusOK || got.body["id"] != created["id"] {
		t.Fatalf("claim: status %d, %v, %v; want task %v", got.status, got.body, got.err, created["id"])
	}
}
