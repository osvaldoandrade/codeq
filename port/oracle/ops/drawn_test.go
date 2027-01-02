package ops

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestADrawnRequestHasTheSameAnswer draws requests to the routes of the API, sends each one to the
// oracle and to a real node, and compares the two answers. CODEQ_CASES is how many, and CODEQ_SEED
// draws those of an earlier run again. The cluster routes get their share from real nodes with
// Raft.
func TestADrawnRequestHasTheSameAnswer(t *testing.T) {
	cases, seed := 200, uint64(time.Now().UnixNano())
	for name, value := range map[string]func(uint64){"CODEQ_CASES": func(n uint64) { cases = int(min(n, 1_000_000)) }, "CODEQ_SEED": func(n uint64) { seed = n }} {
		if text := os.Getenv(name); text != "" {
			n, err := strconv.ParseUint(text, 10, 64)
			if err != nil || name == "CODEQ_CASES" && n == 0 {
				t.Fatalf("%s=%s: %v", name, text, err)
			}
			value(n)
		}
	}
	draw := drawing{rand.New(rand.NewPCG(seed, 0))} // #nosec G404 -- a test that can be repeated
	var ofCluster []vector
	real := realServer(t)
	routes, statuses := Routes(), map[string]int{}
	for i := range cases {
		route := routes[draw.IntN(len(routes))]
		question := draw.request(route)
		if strings.Contains(route.Path, "/cluster/") && len(ofCluster) < cases/5 {
			if v, sensible := asVector("http.cluster", append([]string{draw.one(nodeAlone, nodeLeads, nodeLeads, nodeVotes, nodeWaits)}, question...)); sensible && !forwards(v) {
				ofCluster = append(ofCluster, v)
				statuses[v.status()]++
				continue
			}
		}
		v, sensible := asVector("http.request", question)
		if !sensible {
			t.Fatalf("the oracle has no answer to %q", question)
		}
		statuses[v.status()]++
		real.same(v)
		if t.Failed() {
			t.Fatalf("question %d; CODEQ_SEED=%d CODEQ_CASES=%d draws it again", i+1, seed, cases)
		}
	}
	t.Logf("CODEQ_SEED=%d: %d questions, %d of them for a cluster, with the statuses %v", seed, cases, len(ofCluster), statuses)
	compareClusters(t, ofCluster)
}

// forwards reports whether a node that does not lead sends the request on to the one that does.
// The oracle has nothing that sends it.
func forwards(v vector) bool {
	asked := string(v.In[0])
	return (asked == nodeVotes || asked == nodeWaits) && !strings.Contains(string(v.In[2]), "/cluster/node")
}

func asVector(op string, question []string) (v vector, sensible bool) {
	in := make([][]byte, len(question))
	for i, field := range question {
		in[i] = []byte(field)
	}
	answer, err := Ask(op, in)
	if err != nil || answer.Fields == nil {
		return vector{}, false
	}
	v.Op = op
	for _, field := range in {
		v.In = append(v.In, field)
	}
	for _, field := range answer.Fields {
		v.Out = append(v.Out, field)
	}
	return v, true
}

// drawing makes up requests.
type drawing struct{ *rand.Rand }

func (d drawing) one(from ...string) string { return from[d.IntN(len(from))] }

// seldom is true in one case of n.
func (d drawing) seldom(n int) bool { return d.IntN(n) == 0 }

var (
	drawnScopes = strings.Fields("codeq:queues:read codeq:queues:manage codeq:dlq:manage codeq:schedules:manage codeq:topics:manage codeq:tasks:cancel codeq:operator codeq:admin codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result")

	// drawnNames are for each parameter of a path.
	drawnNames = map[string][]string{
		":id":        {"t1", "t1", "t2", "t3", "t4", "t5", "t6", "o1", "t9", "n2", "n3", "n9", callbackFailed, callbackPending, "m7:mail"},
		":command":   {"render", "render", "RENDER", "bytes", "parse", "orders:mail", "orders:search", "orders", "none", "cf-build"},
		":topicName": {"orders", "orders", "empty", "none", "Orders", "cf-build"},
		":name":      {"mail", "search", "none", "nightly", "nightly", "build", "a_b"},
		":group":     {"0", "0", "1", "-1", "x", "00"},
	}

	// drawnFields are the fields of all bodies, with values that some of them take.
	drawnFields = map[string][]string{
		"command": {`"render"`, `"render"`, `"parse"`, `"orders"`, `"cf-build"`, `"orders:mail"`, `"new"`}, "payload": {`{"n":1}`, `"<b>"`, `1.0`, `null`}, "priority": {"0", "5", "9", "10"}, "webhook": {`"https://hooks.example/x"`, `"http://127.0.0.1"`}, "maxAttempts": {"1", "3"}, "maxDeferrals": {"1"},
		"taskId": {`"t1"`, `"t3"`, `"t9"`, `"new-task"`}, "deduplicationKey": {`"d"`}, "idempotencyKey": {`"k"`}, "expiresAt": {`"2999-01-01T00:00:00Z"`}, "runAt": {`"2999-01-01T00:00:00.5+03:00"`, `"2001-01-01T00:00:00Z"`, `"2999-01-01T00:00:00+24:60"`}, "delaySeconds": {"0", "60", "-1"},
		"metadata": {`{"order":"42"}`, `{"a":5}`}, "concurrencyKey": {`"c"`}, "concurrencyLimit": {"1", "2"}, "traceParent": {`"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"`}, "messageId": {`"m7"`, `"m8"`}, "tasks": {`[{"command":"render","payload":1},{"command":"a b","payload":1}]`},
		"commands": {`["render"]`, `["bytes"]`, `["render","orders:mail"]`, `["none"]`, `[]`}, "leaseSeconds": {"30", "0", "100000"}, "waitSeconds": {"0"}, "count": {"1", "2", "3", "4"}, "workerId": {`"w1"`},
		"extendSeconds": {"60", "0"}, "progress": {`{"percent":50}`}, "reason": {`"late"`, `"<b>"`}, "retryable": {"true", "false"}, "backoff": {"true"},
		"status": {`"COMPLETED"`, `"FAILED"`, `"RUNNING"`}, "result": {`{"ok":true}`, `{"a":1e21,"b":"é"}`}, "error": {`"boom"`}, "artifacts": {`[{"name":"a","contentBase64":"PGI+"}]`, `[{"name":"a","url":"https://x"}]`}, "results": {`[{"taskId":"t1","status":"COMPLETED","result":{}}]`, `[{"taskId":"t4","status":"FAILED","error":"x"},{"taskId":"t1","status":"FAILED","error":"x"}]`},
		"limit": {"5", "0"}, "before": {`"2001-01-01T00:00:00Z"`}, "priorityTiers": {`[0]`, `[0,5]`, `[5,0]`}, "retentionSeconds": {"3600"}, "deadLetterTopicRef": {`"orders"`, `"none"`, `"empty"`}, "filter": {`{"metadata":{"a":"b"}}`}, "maxConsumers": {"3"}, "maxDispatchPerSecond": {"2.5", "0"}, "dispatchBurst": {"2"}, "dlqRetentionSeconds": {"60"}, "maxInFlightPerKey": {"2"}, "ordered": {"true"}, "absoluteExpiry": {"true"}, "visibilityFloor": {`"2999-01-01T00:00:00Z"`}, "retry": {`{"policy":"exponential","baseSeconds":5,"maxSeconds":900}`, `{"policy":"x"}`},
		"cron": {`"0 3 * * *"`, `"@daily"`, `"* * * * * *"`}, "timezone": {`"UTC"`, `"Europe/Lisbon"`, `"Nowhere"`}, "paused": {"true"}, "catchUp": {`{"policy":"all"}`, `{"policy":"one"}`, `{"policy":"x"}`}, "overlap": {`"skip"`, `"allow"`, `"x"`}, "jitterSeconds": {"5"}, "traceState": {`"a=b"`},
		"id": {`"n1"`, `"n2"`, `"n3"`, `"n4"`}, "raftAddr": {`"n1:7000"`, `"n3:7000"`, `"n4:7000"`}, "httpAddr": {`"http://n3:8080"`, `"http://n1:8080"`}, "to": {`"n1"`, `"n2"`, `"n9"`}, "action": {`"fence"`, `"add_learner"`, `"remove"`, `"transfer"`, `"x"`}, "clusterId": {`"c1"`, `"c1"`, `"c2"`}, "groups": {"1", "0"},
	}

	// drawnPolicy are the fields of a topic and of a subscription that few of them have.
	drawnPolicy = "retentionSeconds dlqRetentionSeconds deadLetterTopicRef maxConsumers maxDispatchPerSecond dispatchBurst maxInFlightPerKey ordered absoluteExpiry visibilityFloor retry"

	// drawnBodies are the fields that the bodies of a route have, by the end of its path.
	drawnBodies = []struct{ path, fields string }{
		{"/tasks", "command payload priority webhook maxAttempts maxDeferrals taskId deduplicationKey idempotencyKey expiresAt runAt delaySeconds metadata concurrencyKey concurrencyLimit traceParent traceState"},
		{"/publish", "payload priority webhook maxAttempts maxDeferrals messageId runAt delaySeconds metadata concurrencyKey concurrencyLimit traceParent traceState"},
		{"/batch/results", "results"},
		{"/claim/batch", "commands leaseSeconds waitSeconds count"},
		{"/tasks/batch", "tasks"},
		{"/claim", "commands leaseSeconds waitSeconds"},
		{"/heartbeat", "extendSeconds"},
		{"/progress", "progress"},
		{"/nack", "delaySeconds reason retryable backoff"},
		{"/defer", "delaySeconds reason"},
		{"/result", "status workerId result error artifacts"},
		{"/cancel", "reason"},
		{"/abandon", "reason"},
		{"/pause", "reason"},
		{"/resume", "reason"},
		{"/cleanup", "limit before"},
		{"/topics/:topicName", "priorityTiers maxAttempts " + drawnPolicy},
		{"/subscriptions/:name", "priorityTiers maxAttempts filter " + drawnPolicy},
		{"/schedules/:name", "cron timezone command payload priority webhook maxAttempts paused catchUp overlap jitterSeconds"},
		{"/cluster/members", "id raftAddr httpAddr"},
		{"/cluster/transfer", "to"},
		{"/node/welcome", "clusterId id raftAddr httpAddr"},
		{"/node/transferred", "clusterId groups"},
		{"/groups/:group", "action clusterId id raftAddr"},
	}

	drawnQueries = map[string][]string{
		"limit": {"1", "2", "5", "0", "-1", "1000", "1001", "x", ""}, "cursor": {"abc", "", "AAAAAAAAAAAvZTE"}, "state": {"ready", "delayed", "inProgress", "dlq", "completed", "failed", "pending", "x"}, "deletionPolicy": {"Delete", "Delete", "delete"}, "purge": {"true", "false", "1"},
		"allTenants": {"true", "false", "x"}, "metadata.order": {"42", "43"}, "since": {"2026-09-01T12:00:01Z", "x"}, "until": {"2026-09-01T12:00:01Z"}, "action": {"queue.purge", "topic.upsert", "x"}, "actor": {"root", "ops"}, "target": {"render", "ORDERS"}, "force": {"true", "x"}, "timeoutSeconds": {"5", "x"}, "waitSeconds": {"0", "-1", "x"}, "metadata": {"order:42", "order", "a:b"},
	}
)

// claims are mostly those of somebody who may.
func (d drawing) claims() string {
	// #nosec G101 -- the claims of tokens that nobody signed
	strong := []string{`{"sub":"root","tid":"acme","role":"ADMIN","eventTypes":["*","cf-build"],"scope":"codeq:operator codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result"}`, `{"sub":"w1","tid":"acme","eventTypes":["*"],"scope":"` + strings.Replace(strings.Join(drawnScopes, " "), "codeq:topics:manage ", "", 1) + `"}`} // that scope makes it a token for topics only
	switch d.IntN(10) {
	case 0:
		return fmt.Sprintf(`{"sub":%q,"tid":%q,"eventTypes":[%q],"scope":%q}`, d.one("w1", "w2"), d.one("acme", "other"), d.one("render", "*", "orders"), d.one(drawnScopes...)+" "+d.one(drawnScopes...))
	case 1:
		return strings.Replace(d.one(strong...), "acme", "other", 1)
	case 2:
		return strings.Replace(strong[1], `"w1"`, `"w2"`, 1)
	default:
		return d.one(strong...)
	}
}

func (d drawing) request(route Route) []string {
	path := route.Path
	for _, parameter := range sortedKeys(drawnNames) {
		names := drawnNames[parameter]
		if at := strings.Index(path+"/", parameter+"/"); at >= 0 {
			name := d.one(names...)
			if d.seldom(20) {
				name = url.PathEscape(d.text())
			}
			path = path[:at] + name + path[at+len(parameter):]
		}
	}
	var query []string
	for _, name := range drawnQueriesOf(route) {
		if d.seldom(2) {
			value := d.one(drawnQueries[name]...)
			if d.seldom(20) {
				value = url.QueryEscape(d.text())
			}
			query = append(query, name+"="+value)
		}
	}
	if query != nil {
		path += "?" + strings.Join(query, "&")
	}
	return []string{route.Method, path, d.claims(), d.body(route)}
}

// drawnQueriesOf are the parameters that the route takes.
func drawnQueriesOf(route Route) []string {
	switch path := route.Path; {
	case strings.HasSuffix(path, "/purge"), strings.HasSuffix(path, "/requeue"):
		return []string{"limit", "state"}
	case route.Method == http.MethodDelete && strings.Contains(path, "/topics/"):
		return []string{"deletionPolicy", "purge"}
	case strings.HasSuffix(path, "/audit"):
		return []string{"limit", "cursor", "since", "until", "action", "actor", "target", "allTenants"}
	case strings.Contains(path, "/cluster/"):
		return []string{"force", "timeoutSeconds"}
	case strings.HasSuffix(path, "/result"):
		return []string{"waitSeconds"}
	case route.Method == http.MethodGet:
		return []string{"limit", "cursor", "state", "allTenants", "metadata", "metadata.order"}
	default:
		return nil
	}
}

func (d drawing) body(route Route) string {
	var fields []string
	for _, known := range drawnBodies {
		if strings.HasSuffix(route.Path, known.path) {
			fields = strings.Fields(known.fields)
			break
		}
	}
	if fields == nil || route.Method == http.MethodGet || route.Method == http.MethodDelete {
		return d.one("", "", "", "{}")
	}
	var parts []string
	for i, name := range fields {
		if i > 1 && d.seldom(2) || d.seldom(12) || strings.Contains(drawnPolicy, name) && !d.seldom(4) {
			continue
		}
		value := d.one(drawnFields[name]...)
		if d.seldom(12) {
			value = d.value(0)
		}
		parts = append(parts, strconv.Quote(name)+":"+value)
	}
	if d.seldom(15) {
		parts = append(parts, `"unknown":`+d.value(0))
	}
	text := []byte("{" + strings.Join(parts, ",") + "}")
	// One byte is another, or is gone. Not for a cluster: its test has other names than the vectors,
	// and the text of a refusal can have a byte of them.
	if d.seldom(12) && !strings.Contains(route.Path, "/cluster/") {
		at := d.IntN(len(text))
		if d.seldom(2) {
			text[at] = d.one("{", "}", `"`, ",", ":", " ", "\x00", "\xff", "0", `\`)[0]
		} else {
			text = append(text[:at], text[at+1:]...)
		}
	}
	return string(text)
}

// value is any JSON value.
func (d drawing) value(depth int) string {
	switch kind := d.IntN(8); {
	case kind == 0 && depth < 4:
		return "[" + d.value(depth+1) + "," + d.value(depth+1) + "]"
	case kind == 1 && depth < 4:
		return `{"a":` + d.value(depth+1) + `,"<é>":` + d.value(depth+1) + "}"
	case kind < 4:
		return d.one("0", "-0", "1", "-1", "1.0", "1e2", "1e400", "2147483648", "9223372036854775808", "0.1", "01", "-")
	case kind < 6:
		return d.one(`""`, `" "`, `"a b"`, `"<&>"`, `"\u2028"`, `"\ud83d"`, `"\ud83d\u0041"`, `"\ud83d\ud83d\ude00"`, `"\u0000"`, "\"\xff\"", "\"\xed\xa0\xbd\"", `"é"`, `"`+strings.Repeat("x", 300)+`"`)
	default:
		return d.one("null", "true", "false", "{}", "[]")
	}
}

func (d drawing) text() string {
	return d.one("a b", "é", "\xff", "a\x00b", "%", "a/b", "..", " render ", strings.Repeat("x", 300), "A", "a:b", "+")
}
