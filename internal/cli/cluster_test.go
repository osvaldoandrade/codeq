package cli

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	doneNode4  = `{"id":"node-4","groups":2,"changed":true}`
	notReady   = `{"error":"member_not_ready","message":"node-4 has entry 10 and the leader has 20"}`
	noLeader   = `{"error":"leader_unavailable","message":"group 1 has no leader now"}`
	upgrading  = `{"error":"feature_unavailable","message":"needs cluster version 3"}`
	refusedNow = `{"error":"member_refused","message":"node-4 cannot join"}`
)

// answers replies with each of its bodies in turn, and with the last one from
// then on. A body that is not an outcome comes with the status 503.
func answers(t *testing.T, bodies ...string) (url string, seen func() []string) {
	t.Helper()
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		requests = append(requests, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+string(raw)))
		body := bodies[min(len(requests), len(bodies))-1]
		switch {
		case body == "": // the connection breaks
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		case body == refusedNow:
			w.WriteHeader(http.StatusConflict)
		case strings.Contains(body, `"error"`):
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string { return requests }
}

func clientFor(t *testing.T, url string) *client {
	t.Helper()
	c, err := newClient(url, "ops", "", false, &tlsSettings{})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// clusterArgs is the command line of a cluster command.
func clusterArgs(url string, args ...string) []string {
	return append([]string{"cluster", "--base-url", url, "--producer-token", "ops"}, args...)
}

func TestClusterCommandsSendTheirRequest(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		answer  string
		request string
		says    string
	}{
		{
			[]string{"add", "node-4", "--raft-addr", "node-4:7000", "--http-addr", "http://node-4:8080"},
			doneNode4,
			`POST /v1/codeq/admin/cluster/members?timeoutSeconds=30 {"id":"node-4","raftAddr":"node-4:7000","httpAddr":"http://node-4:8080"}`,
			"node-4 is a member of the cluster and votes in all 2 shard groups",
		},
		{[]string{"remove", "node-4"}, doneNode4, "DELETE /v1/codeq/admin/cluster/members/node-4?force=false", "node-4 is no member of the cluster any more"},
		{[]string{"remove", "node 4?", "--force"}, doneNode4, "DELETE /v1/codeq/admin/cluster/members/node%204%3F?force=true", "no member"},
		{
			[]string{"remove", "node-9"},
			`{"id":"node-9","groups":2,"changed":false}`, "DELETE /v1/codeq/admin/cluster/members/node-9?force=false",
			"nothing to do: the cluster has no member node-9",
		},
		{
			[]string{"remove", "node-3", "--force"},
			`{"id":"node-3","groups":2,"changed":true,"recovery":{"restart":"node-1","lost":["node-2","node-3"],"stay":["node-1"]}}`, "DELETE /v1/codeq/admin/cluster/members/node-3?force=true",
			"node-1 goes on alone when it starts the next time and leaves node-2, node-3 behind, which must never come back with the old data directory\n" +
				"give up every other lost member on node-1 as well, restart it, and run this command again; the others that are left follow when they start again\n" +
				"do not restart node-1 if a node is left that is not named here: it has missed that one, which has to go on instead\n",
		},
		{[]string{"transfer"}, `{"id":"node-2","groups":1,"changed":true}`, "POST /v1/codeq/admin/cluster/transfer {}", "node-2 leads the shard group"},
		{[]string{"transfer", "node-4"}, doneNode4, `POST /v1/codeq/admin/cluster/transfer {"to":"node-4"}`, "node-4 leads all 2 shard groups"},
	} {
		url, seen := answers(t, tc.answer)
		said := output(t, clusterArgs(url, tc.args...)...)
		if got := seen(); len(got) != 1 || got[0] != tc.request || !strings.Contains(said, tc.says) {
			t.Errorf("codeq cluster %q sent %q and said %q; want %q and %q", tc.args, got, said, tc.request, tc.says)
		}
	}
}

func TestClusterMembersShowsEveryGroup(t *testing.T) {
	const overview = `{"clusterId":"c","groups":[
		{"group":0,"leader":"n1","members":[
			{"id":"n1","raftAddr":"n1:7000","httpAddr":"http://n1:8080","suffrage":"voter","leader":true,"appliedIndex":120},
			{"id":"n4","raftAddr":"n4:7000","httpAddr":"","suffrage":"non-voter","leader":false,"lastContactMs":15,"problem":"its HTTP address is not known"}]},
		{"group":1,"leader":"","members":[{"id":"n1","raftAddr":"n1:7001","httpAddr":"http://n1:8080","suffrage":"voter","leader":false}]}],
		"leftover":[{"id":"n5","raftAddr":"n5:7000","httpAddr":"http://n5:8080"}]}`
	url, seen := answers(t, overview)
	want := `GROUP  MEMBER  ROLE          RAFT ADDRESS  HTTP ADDRESS    APPLIED  LAST CONTACT
0      n1      leader        n1:7000       http://n1:8080  120      -
0      n4      non-voter     n4:7000       -               -        15ms  its HTTP address is not known
1      n1      voter         n1:7001       http://n1:8080  -        -
-      n5      not finished  n5:7000       http://n5:8080  -        -
`
	if got := output(t, clusterArgs(url, "members")...); got != want {
		t.Errorf("codeq cluster members printed\n%s\nwant\n%s", got, want)
	}
	if got := output(t, clusterArgs(url, "members", "--json")...); got != overview+"\n" {
		t.Errorf("codeq cluster members --json printed %s", got)
	}
	if got := seen(); got[0] != "GET /v1/codeq/admin/cluster/members" {
		t.Errorf("the request is %q", got[0])
	}

	for answer, last := range map[string]string{
		`{"groups":[],"recovery":{"restart":"n1","lost":["n2","n3"],"stay":["n1","n4","n5"]}}`:             "\nn1 goes on with n4, n5 when it starts the next time and leaves n2, n3 behind, which must never come back with the old data directory\n",
		`{"groups":[],"recovery":{"restart":"n1","lost":["n4","n5"],"stay":["n1"]},"awaited":["n4","n5"]}`: "\nn1 goes on alone when it starts the next time and leaves n4, n5 behind, which must never come back with the old data directory\n",
		`{"groups":[],"awaited":["n4","n5"]}`: "LAST CONTACT\nthere is no leader until these have gone on without the lost members as well: n4, n5\n" +
			"start each of them again, or give it up too if it does not come back (codeq cluster remove <id> --force)\n",
	} {
		url, _ := answers(t, answer)
		if got := output(t, clusterArgs(url, "members")...); !strings.HasSuffix(got, last) {
			t.Errorf("codeq cluster members printed\n%s\nwant it to end with%s", got, last)
		}
	}
}

// A change stops when the leader changes or a new member needs more time. The
// command goes on by itself, and says once what it waits for.
func TestAChangeIsRepeatedUntilItIsMade(t *testing.T) {
	t.Parallel()
	url, seen := answers(t, notReady, notReady, "", noLeader, doneNode4)
	var progress bytes.Buffer
	o := &operator{client: clientFor(t, url), token: "ops", progress: &progress, pause: time.Millisecond}
	outcome, requests, err := o.change(http.MethodPost, "/change", nil, time.Minute)
	if err != nil || outcome.ID != "node-4" || requests != 5 || len(seen()) != 5 {
		t.Fatalf("%+v after %d requests, %v", outcome, requests, err)
	}
	lines := strings.Split(strings.TrimSpace(progress.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "has entry 10") || !strings.Contains(lines[2], "group 1 has no leader") {
		t.Errorf("it said %q", lines)
	}
}

func TestWhatAChangeDoesNotWaitFor(t *testing.T) {
	t.Parallel()
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	refused, _ := answers(t, refusedNow)
	belowTheVersion, _ := answers(t, upgrading)
	never, seen := answers(t, notReady)
	proxy, _ := fakeServer(t, http.StatusForbidden, "<html>")
	change := func(url string, within time.Duration) (int, error) {
		o := &operator{client: clientFor(t, url), token: "ops", progress: io.Discard, pause: time.Millisecond}
		_, requests, err := o.change(http.MethodPost, "/change", nil, within)
		return requests, err
	}
	for name, tc := range map[string]struct {
		url  string
		code *domain.Error
		says string
	}{
		"nobody listens":         {down.URL, nil, "connect: connection refused"},
		"it is refused":          {refused, domain.ErrMemberRefused, "node-4 cannot join"},
		"the cluster upgrades":   {belowTheVersion, domain.ErrFeatureUnavailable, "needs cluster version 3"},
		"something else answers": {proxy.URL, nil, "error (403): <html>"},
	} {
		requests, err := change(tc.url, time.Minute)
		if err == nil || requests != 1 || !strings.Contains(err.Error(), tc.says) || tc.code != nil && !errors.Is(err, tc.code) {
			t.Errorf("%s: %d requests and %v, want one and %q", name, requests, err, tc.says)
		}
	}
	requests, err := change(never, 50*time.Millisecond)
	if !errors.Is(err, domain.ErrMemberNotReady) || !strings.Contains(err.Error(), "run the command again") || requests < 2 || requests != len(seen()) {
		t.Errorf("a member that does not catch up: %d requests and %v", requests, err)
	}
}

func TestClusterCommandsCheckTheirArguments(t *testing.T) {
	url, seen := answers(t, doneNode4)
	for args, says := range map[string]string{
		"add":                        "accepts 1 arg(s)",
		"add n4":                     `required flag(s) "http-addr", "raft-addr" not set`,
		"add n4 --raft-addr n4:7000": `required flag(s) "http-addr" not set`,
		"remove":                     "accepts 1 arg(s)",
		"transfer n1 n2":             "accepts at most 1 arg(s)",
		"members n1":                 "unknown command",
		"remove n4 --producer-token= --worker-token=": "token is required",
	} {
		if err := run(t, clusterArgs(url, strings.Fields(args)...)...); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("codeq cluster %s: %v, want %q", args, err, says)
		}
	}
	if got := seen(); len(got) != 0 {
		t.Errorf("the server got %q", got)
	}
}

// What a command needs to know to be used is in its help.
func TestHelpOfTheClusterCommands(t *testing.T) {
	for command, says := range map[string]string{
		"": "codeq:operator", "add": "Start the node first, with raft.join", "remove": "Ask one that names every node that is\nleft",
	} {
		if got := output(t, clusterArgs("http://localhost", append(strings.Fields(command), "--help")...)...); !strings.Contains(got, says) {
			t.Errorf("codeq cluster %s --help does not say %q:\n%s", command, says, got)
		}
	}
}
