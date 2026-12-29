package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	doneNode4  = `{"id":"node-4","groups":2,"changed":true}`
	notReady   = `{"error":"member_not_ready","message":"node-4 has entry 10 and the leader has 20"}`
	noLeader   = `{"error":"leader_unavailable","message":"group 1 has no leader now"}`
	upgrading  = `{"error":"feature_unavailable","message":"needs cluster version 3"}`
	refusedNow = `{"error":"member_refused","message":"node-4 cannot join"}`
)

// answers replies with each of its bodies in turn, and with the last one from
// then on.
func answers(t *testing.T, bodies ...string) (url string, seen func() []string) {
	t.Helper()
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		requests = append(requests, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+string(raw)))
		_, _ = io.WriteString(w, bodies[min(len(requests), len(bodies))-1])
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string { return requests }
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
		{[]string{"remove", "node-4"}, doneNode4, "DELETE /v1/codeq/admin/cluster/members/node-4", "node-4 is no member of the cluster any more"},
		{[]string{"remove", "node 4?", "--force"}, doneNode4, "DELETE /v1/codeq/admin/cluster/members/node%204%3F?force=true", "no member"},
		{
			[]string{"remove", "node-9"},
			`{"id":"node-9","groups":2,"changed":false}`, "DELETE /v1/codeq/admin/cluster/members/node-9",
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

// clusterChanges are the commands that change a cluster.
var clusterChanges = []string{
	"cluster add node-4 --raft-addr node-4:7000 --http-addr http://node-4:8080",
	"cluster remove node-4", "cluster remove node-4 --force", "cluster transfer", "cluster transfer node-4",
}

// A change stops when the leader changes or a new member needs more time. The
// command goes on by itself, and says once what it waits for.
func TestAChangeIsRepeatedUntilItIsMade(t *testing.T) {
	withoutSettings(t)
	for _, line := range clusterChanges {
		server := &node{replies: replies(t, "503 "+notReady, "503 "+notReady, "cut", "cut", "cut", "502 <html>", "503 "+noLeader, "200 "+doneNode4)}
		var done ended
		synctest.Test(t, func(t *testing.T) { done = shell{node: server}.codeq(t, line) })
		if got := server.requests(); done.status != 0 || !strings.Contains(done.stdout, "node-4 ") || len(got) != 8 || got[0] != got[7] {
			t.Errorf("codeq %s ended with %d after the requests %q", line, done.status, got)
		}
		lines := strings.Split(strings.TrimSpace(done.stderr), "\n")
		if !strings.Contains(lines[0], "has entry 10") || !strings.Contains(lines[len(lines)-1], "group 1 has no leader") || strings.Count(done.stderr, "has entry 10") != 1 {
			t.Errorf("codeq %s said %q", line, lines)
		}
	}
}

func TestWhatAChangeDoesNotWaitFor(t *testing.T) {
	withoutSettings(t)
	for name, tc := range map[string]struct {
		reply    string
		requests int
		says     string
	}{
		"nobody listens":         {"nobody", 2, "connection refused"}, // it can be about to start
		"it is refused":          {"409 " + refusedNow, 1, "member_refused: node-4 cannot join"},
		"the cluster upgrades":   {"503 " + upgrading, 1, "feature_unavailable: needs cluster version 3"},
		"something else answers": {"403 <html>", 1, "403 Forbidden"},
	} {
		for _, line := range clusterChanges {
			server := &node{replies: replies(t, tc.reply)}
			var done ended
			synctest.Test(t, func(t *testing.T) { done = shell{node: server}.codeq(t, line) })
			if got := server.requests(); done.status == 0 || len(got) != tc.requests || !strings.Contains(done.stderr, tc.says) {
				t.Errorf("%s: codeq %s ended with %d after %d requests, want %d, and said\n%s", name, line, done.status, len(got), tc.requests, done.stderr)
			}
		}
	}
	for _, line := range clusterChanges {
		server := &node{replies: replies(t, "503 "+notReady)}
		synctest.Test(t, func(t *testing.T) {
			began := time.Now()
			done := shell{node: server}.codeq(t, line+" --timeout 1m")
			if took := time.Since(began); done.status == 0 || took != time.Minute || len(server.requests()) < 5 ||
				!strings.Contains(done.stderr, "member_not_ready: node-4 has entry 10") || !strings.Contains(done.stderr, "Run the command again") {
				t.Errorf("a member that does not catch up: codeq %s ended with %d after %v and %d requests, and said\n%s", line, done.status, took, len(server.requests()), done.stderr)
			}
		})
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
