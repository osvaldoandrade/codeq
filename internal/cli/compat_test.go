package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var record = flag.String("record", "", "path of a codeq to record "+recordings+" from")

const recordings = "testdata/v0.8.0.txt"

// differs is where the output is another one than that of v0.8.0 on purpose.
var differs = []struct{ why, old, now string }{
	{
		"the worker got the same task again at once, hundreds of times in a second",
		"Task claimed: task-1 (abandon)\n", "Task claimed: task-1 (abandon), back in the queue in 5 s\n",
	},
	{
		"no identity service belongs to codeQ, so without one there are no routes",
		"Login URL: https://api.storifly.ai/v1/accounts/signInWithPassword?key={{apiKey}}\n• Token Path: idToken\n" +
			"• Exchange URL: https://api.storifly.ai/v1/accounts/token/exchange?key={{apiKey}}\n• Exchange Token Path: accessToken\n• Audience: codeq-producer\n",
		"Login URL: <unset>\n• Token Path: <unset>\n• Exchange URL: <unset>\n• Exchange Token Path: <unset>\n• Audience: <unset>\n",
	},
	{"nor is there one to propose", "IAM Base URL [https://api.storifly.ai/v1/accounts]: ", "IAM Base URL: "},
}

// Scripts that were written for v0.8.0 go on: the commands have the same names and flags,
// print the same on the standard output and end with the same status. An error has the
// same reason, but the text that errorNow describes.
func TestScriptsForV080GoOn(t *testing.T) {
	srv := httptest.NewServer(recordedServer())
	defer srv.Close()
	home := t.TempDir()
	hide, show := strings.NewReplacer(srv.URL, "{server}", home, "{home}"), strings.NewReplacer("{server}", srv.URL, "{home}", home)

	blocks := readBlocks(t, recordings)
	var then strings.Builder
	for i := range blocks {
		b := &blocks[i]
		if b.command == "" {
			continue
		}
		env, args := b.words(show)
		p := process{binary: *record, dir: home, env: env, args: args, stdin: show.Replace(b.stdin), until: b.until}
		got := p.run(t)
		got.stdout, got.stderr = hide.Replace(got.stdout), hide.Replace(got.stderr)
		if *record != "" {
			b.ended = got
			continue
		}
		want := b.stdout
		then.WriteString(want)
		for _, d := range differs {
			want = strings.ReplaceAll(want, d.old, d.now)
		}
		if got.status != b.status || got.stdout != want {
			t.Errorf("%s ended with %d and printed\n%swant %d and\n%s", b.command, got.status, got.stdout, b.status, want)
		}
		if errs := errorNow(b.stderr); errs == "" && got.stderr != "" || !strings.HasPrefix(got.stderr, errs) {
			t.Errorf("%s said\n%swant\n%s", b.command, got.stderr, errs)
		}
	}
	if *record != "" {
		writeBlocks(t, recordings, blocks)
		return
	}
	for _, d := range differs {
		if !strings.Contains(then.String(), d.old) {
			t.Errorf("v0.8.0 did not print %q: take that out of the list", d.old)
		}
	}
}

// A newer command line reads the profiles that an older one has written
// (docs/compatibility.md). The file is what codeq v0.8.0 wrote, with every setting that a
// profile had then. A later release can add one, and none of these goes or gets another
// name.
func TestTheProfilesOfV080AreRead(t *testing.T) {
	written, err := os.ReadFile(filepath.Join("testdata", "config-v0.8.0.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("CODEQ_CONFIG_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), written, 0o600); err != nil {
		t.Fatal(err)
	}
	want := cliConfig{CurrentProfile: "prod", Profiles: map[string]profile{
		"dev": {
			BaseURL: "http://localhost:8080", Token: "dev-token", TLS: tlsSettings{Insecure: true},
			Auth: authConfig{Login: loginConfig{Headers: map[string]string{}}, Exchange: exchangeConfig{Headers: map[string]string{}, Scopes: []string{}}},
		},
		"prod": {
			BaseURL: "https://codeq.example.com", IAMBaseURL: "https://id.example.com/v1/accounts", IAMAPIKey: "key-1",
			Token: "token-1", ProducerToken: "producer-1", WorkerToken: "worker-1", Admin: true,
			Auth: authConfig{
				Login: loginConfig{
					URLTemplate: "https://id.example.com/login?key={{apiKey}}", Method: http.MethodPost, Headers: map[string]string{"X-Client": "codeq"},
					BodyTemplate: `{"email":"{{email}}","password":"{{password}}"}`, ContentType: "application/json", TokenPath: "idToken",
				},
				Exchange: exchangeConfig{
					URLTemplate: "https://id.example.com/exchange?key={{apiKey}}", Method: http.MethodPut, Headers: map[string]string{"X-Tenant": "acme"},
					ContentType: "text/plain", TokenPath: "accessToken", Audience: "codeq-producer", TenantID: "acme", Scopes: []string{"codeq:claim", "codeq:result"},
				},
			},
			TLS: tlsSettings{CACert: "/etc/codeq/ca.pem", ClientCert: "/etc/codeq/client.pem", ClientKey: "/etc/codeq/client.key"},
		},
	}}
	got, _, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the profiles of v0.8.0 are read as\n%+v\nwant\n%+v", got, want)
	}
}

// refusedThen matches what v0.8.0 said about a request that the server refused.
var refusedThen = regexp.MustCompile(`error \((\d+)\): (\{.*\})`)

// errorNow returns how an error of v0.8.0 begins now. It said each error twice, with
// "Error:" first and then with "[ERROR]", and showed the JSON of the server.
func errorNow(stderr string) string {
	_, said, ok := strings.Cut(stderr, "[ERROR] ")
	if !ok {
		return ""
	}
	said = refusedThen.ReplaceAllStringFunc(said, func(text string) string {
		parts := refusedThen.FindStringSubmatch(text)
		var e struct{ Error, Message string }
		_ = json.Unmarshal([]byte(parts[2]), &e)
		return fmt.Sprintf("%s: %s (HTTP %s, request r-1)", e.Error, e.Message, parts[1])
	})
	return "[ERROR] " + strings.TrimRight(said, "\n")
}

// recordedServer answers what the recorded commands ask, always in the same way.
func recordedServer() http.Handler {
	mux := http.NewServeMux()
	reply := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	const task = `{"id":"task-1","command":"render_video","payload":"{\"n\":12345678901234567890}","status":"PENDING","createdAt":"2026-12-25T10:00:00Z"}`
	mux.HandleFunc("POST /v1/codeq/tasks", func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), `"refused"`) {
			reply(http.StatusConflict, `{"error":"idempotency_conflict","message":"this key belongs to another task"}`)(w, r)
			return
		}
		reply(http.StatusAccepted, task)(w, r)
	})
	mux.HandleFunc("GET /v1/codeq/tasks/task-1", reply(http.StatusOK, task))
	mux.HandleFunc("GET /v1/codeq/tasks/task-1/result", reply(http.StatusOK, `{"result":{"taskId":"task-1","status":"COMPLETED","result":{"n":1.10}},"task":`+task+`}`))
	mux.HandleFunc("GET /v1/codeq/tasks/waiting/result", reply(http.StatusNotFound, `{"error":"not_found","message":"this task has no result yet"}`))
	mux.HandleFunc("GET /v1/codeq/admin/queues/render_video", reply(http.StatusOK, `{"command":"render_video","ready":3,"delayed":1,"inProgress":2,"dlq":0,"paused":false}`))
	mux.Handle("POST /v1/codeq/tasks/claim", claimOnce())
	mux.HandleFunc("POST /v1/codeq/tasks/task-1/", reply(http.StatusNoContent, ""))
	recordedCluster(mux, reply)
	mux.HandleFunc("POST /v1/accounts/signInWithPassword", reply(http.StatusOK, `{"idToken":"the-token-of-the-login"}`))
	mux.HandleFunc("POST /v1/accounts/token/exchange", reply(http.StatusOK, `{"accessToken":"tok-after-the-exchange"}`))
	mux.HandleFunc("/", reply(http.StatusNotFound, `{"error":"task_not_found","message":"no such task"}`))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", "r-1")
		switch token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); {
		case token == "reader":
			reply(http.StatusForbidden, `{"error":"forbidden","message":"the token lacks the scope codeq:admin"}`)(w, r)
		case strings.HasPrefix(token, "tok"), strings.HasPrefix(r.URL.Path, "/v1/accounts/"):
			mux.ServeHTTP(w, r)
		default:
			reply(http.StatusUnauthorized, `{"error":"unauthorized","message":"invalid token"}`)(w, r)
		}
	})
}

func recordedCluster(mux *http.ServeMux, reply func(status int, body string) http.HandlerFunc) {
	const members = "/v1/codeq/admin/cluster/members"
	mux.HandleFunc("GET "+members, reply(http.StatusOK, `{"clusterId":"c","groups":[{"group":0,"leader":"n1","members":[`+
		`{"id":"n1","raftAddr":"n1:7000","httpAddr":"http://n1:8080","suffrage":"voter","leader":true,"appliedIndex":120},`+
		`{"id":"n4","raftAddr":"n4:7000","httpAddr":"","suffrage":"non-voter","leader":false,"lastContactMs":15,"problem":"its HTTP address is not known"}]}],`+
		`"leftover":[{"id":"n5","raftAddr":"n5:7000","httpAddr":"http://n5:8080"}]}`))
	mux.HandleFunc("POST "+members, func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), `"refused"`) {
			reply(http.StatusConflict, `{"error":"member_refused","message":"another node has this address"}`)(w, r)
			return
		}
		reply(http.StatusOK, `{"id":"n4","groups":2,"changed":true}`)(w, r)
	})
	mux.HandleFunc("DELETE "+members+"/n4", reply(http.StatusOK, `{"id":"n4","groups":2,"changed":true}`))
	mux.HandleFunc("DELETE "+members+"/none", reply(http.StatusOK, `{"id":"none","groups":2,"changed":false}`))
	mux.HandleFunc("DELETE "+members+"/lost", reply(http.StatusOK, `{"id":"lost","groups":2,"changed":true,"recovery":{"restart":"n1","lost":["n2","lost"],"stay":["n1","n3"]}}`))
	mux.HandleFunc("POST /v1/codeq/admin/cluster/transfer", func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), "n4") {
			reply(http.StatusOK, `{"id":"n4","groups":2,"changed":true}`)(w, r)
			return
		}
		reply(http.StatusOK, `{"id":"n2","groups":1,"changed":true}`)(w, r)
	})
}

// claimOnce has one task for each worker, and nothing after that.
func claimOnce() http.Handler {
	var (
		mu      sync.Mutex
		claimed = map[string]bool{}
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var asked struct {
			Commands []string `json:"commands"`
		}
		_ = json.NewDecoder(r.Body).Decode(&asked)
		queue := asked.Commands[len(asked.Commands)-1]
		mu.Lock()
		first := !claimed[queue]
		claimed[queue] = true
		mu.Unlock()
		if first {
			_, _ = fmt.Fprintf(w, `{"id":"task-1","command":%q,"payload":"{}","status":"IN_PROGRESS","attempts":1}`, queue)
			return
		}
		select {
		case <-r.Context().Done():
		case <-time.After(200 * time.Millisecond):
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
