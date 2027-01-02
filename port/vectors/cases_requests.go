//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/port/oracle/ops"
)

// Tokens of requests.
const (
	// #nosec G101 -- the claims of a token that nobody signed
	tenantToken = `{"sub":"w1","tid":"acme","scope":"codeq:claim"}`
	// #nosec G101 -- the claims of a token that nobody signed
	adminToken = `{"sub":"root","tid":"acme","role":"ADMIN"}`
	strangers  = `{"sub":"w9","tid":"other"}`
	// #nosec G101 -- the claims of a token that nobody signed
	otherAdmin = `{"sub":"root","tid":"other","role":"ADMIN"}`
	reserved   = `{"sub":"w1","tid":"acme","eventTypes":["cf-build"]}`
	// #nosec G101 -- the claims of a token that nobody signed
	otherWorker = `{"sub":"w2","tid":"acme","eventTypes":["*"],"scope":"codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result"}`
	// #nosec G101 -- the claims of a token that nobody signed
	operatorToken = `{"sub":"ops","tid":"acme","scope":"codeq:operator"}`
)

func post(path, body string) question {
	return ask("http.request", "POST", "/v1/codeq"+path, tenantToken, body)
}

func admin(method, path, body string) question {
	return ask("http.request", method, "/v1/codeq/admin"+path, adminToken, body)
}

// work is a request of a worker that may do everything with the tasks of a queue.
func work(path, body string) question {
	return ask("http.request", "POST", "/v1/codeq"+path, workerToken, body)
}

// brokenBodies are bodies that are no object, or that have something odd around them.
func brokenBodies(object string) []string {
	inner := strings.TrimSuffix(strings.TrimPrefix(object, "{"), "}")
	return []string{
		object, "", " ", "null", "[]", `"x"`, "5", "{", "{}", object + " ", object + "x", object + object, "\ufeff" + object, " \n" + object, "{" + inner + ",}", "{" + inner + `,"unknown":1}`, "{" + inner + `,"a\u0000b":1}`, "{" + inner + ",\"\xff\":1}", "{'a':1}", "{" + inner + "} // x",
	}
}

func requestCases() []question {
	return concat(fuzzSeeds()["FuzzCreateExpiryContext"], createRequests(), publishRequests(), batchRequests(), workerRequests(), resultRequests(), queueRequests(), administrationRequests(), listRequests())
}

// createFields are fields of a create next to its command and payload.
var createFields = []string{
	`"priority":5`, `"priority":5.0`, `"priority":5.5`, `"priority":"5"`, `"priority":null`, `"priority":1e1`, `"priority":9223372036854775808`, `"priority":-1`, `"priority":9`, `"priority":10`, `"priority":99`, `"PRIORITY":7`, `"priority":1,"Priority":2`, `"priority":true`,
	`"webhook":"https://hooks.example"`, `"webhook":5`, `"maxAttempts":3`, `"maxAttempts":-3`, `"maxDeferrals":2`, `"taskId":"t-1"`, `"taskId":"a b"`, `"taskid":"t-2"`, `"deduplicationKey":"d"`, `"deduplicationKey":"a\u0000b"`,
	`"idempotencyKey":"k"`, `"idempotencyKey":""`, `"idempotencyKey":"a\nb"`, `"idempotencyKey":"\ud83d"`, `"idempotencyKey":"` + repeated(256) + `"`, `"idempotencyKey":"` + repeated(257) + `"`, "\"idempotencyKey\":\"\xff\"",
	`"expiresAt":"2999-01-01T00:00:00Z"`, `"expiresAt":"2999-01-01T00:00:00.5+03:00"`, `"expiresAt":"2999-01-01"`, `"expiresAt":5`, `"runAt":"2026-10-19T12:30:59Z"`, `"runAt":"2026-10-19T12:30:59.5+03:00"`, `"runAt":"2999-01-01T00:00:00.5-03:00"`, `"runAt":"2026-10-19T12:30:59+24:60"`, `"runAt":"2999-01-01T00:00:00+24:60"`, `"expiresAt":"2999-01-01T00:00:00+24:60"`, `"runAt":"tomorrow"`, `"runAt":""`, `"runAt":null`, `"delaySeconds":5`, `"delaySeconds":-5`, `"delaySeconds":-5,"runAt":"x"`, `"delaySeconds":5,"runAt":"2026-10-19T12:30:59Z"`,
	`"metadata":{"a":"b"}`, `"metadata":{}`, `"metadata":null`, `"metadata":{"a":5}`, `"metadata":{"a":"b","a":"c"}`, `"metadata":{"A":"b","a":"c"}`, `"metadata":{"":""}`, `"metadata":[]`, `"concurrencyKey":"c"`, `"concurrencyKey":"c","concurrencyLimit":2`, `"concurrencyLimit":2`,
	`"traceParent":"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01","traceState":"k=v"`, `"traceParent":"x"`, `"traceState":"k=v"`, `"traceParent":"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-00"`, `"traceParent":"00-00000000000000000000000000000000-b7ad6b7169203331-01"`, `"traceParent":"00-0AF7651916CD43DD8448EB211C80319C-b7ad6b7169203331-01"`, `"traceParent":"01-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01-more"`, `"command":"parse"`, `"payload":2`,
}

func createRequests() []question {
	const plain = `{"command":"render","payload":{"n":1}}`
	var questions []question
	for _, body := range brokenBodies(plain) {
		questions = append(questions, post("/tasks", body))
	}
	for _, field := range createFields {
		questions = append(questions, post("/tasks", `{"command":"render","payload":1,`+field+`}`))
	}
	for _, command := range []string{`"Render"`, `" render "`, `""`, `"a b"`, `null`, `5`, `"cf-build"`, `"CF-build"`, `"a\u002fb"`, `"` + repeated(201) + `"`} {
		body := `{"command":` + command + `,"payload":1}`
		questions = append(questions, post("/tasks", body), ask("http.request", "POST", "/v1/codeq/tasks", reserved, body), ask("http.request", "POST", "/v1/codeq/tasks", adminToken, body), ask("http.request", "POST", "/v1/codeq/tasks", publishClaims, body))
	}
	for _, payload := range []string{`null`, ` null `, `""`, `0`, `false`, `{"z":1.0,"a":"<b>","a":1e400}`, `"\ud83d"`, "\"\xff\"", `01`, `{"a":1,}`} {
		questions = append(questions, post("/tasks", `{"command":"render","payload":`+payload+`}`), post("/tasks", `{"command":"render","expiresAt":"2999-01-01T00:00:00Z","payload":`+payload+`}`))
	}
	questions = append(questions, post("/tasks", `{"command":"render","payload":1,"x":`+nested(10000)+`}`), post("/tasks", `{"command":"render","payload":`+nested(9999)+`}`), post("/tasks", `{"command":"render","payload":`+nested(10000)+`}`))
	orders := `{"command":"orders","payload":1`
	return append(questions, post("/tasks", `{"payload":1}`), post("/tasks", `{"command":"render"}`), ask("http.request", "POST", "/v1/codeq/tasks", publishClaims, orders+`}`), ask("http.request", "POST", "/v1/codeq/tasks", publishClaims, orders+`,"webhook":"https://x"}`), ask("http.request", "POST", "/v1/codeq/tasks", publishClaims, orders+`,"idempotencyKey":"k"}`), ask("http.request", "POST", "/v1/codeq/tasks", tenantToken, `{"command":"render","payload":1,"idempotencyKey":"K 1"}`))
}

func publishRequests() []question {
	const path = "/topics/orders/publish"
	var questions []question
	for _, body := range brokenBodies(`{"payload":{"n":1}}`) {
		questions = append(questions, post(path, body))
	}
	for _, field := range append(createFields, `"messageId":"m1"`, `"messageId":5`, `"messageID":"m2"`) {
		questions = append(questions, post(path, `{"payload":1,`+field+`}`))
	}
	return append(questions, post("/topics/cf-build/publish", `{"payload":1}`), ask("http.request", "POST", "/v1/codeq/topics/cf-build/publish", reserved, `{"payload":1}`), post(path, `{"payload":null}`), post("/topics/Orders%2Fx/publish", `{"payload":1}`))
}

func batchRequests() []question {
	item := func(fields string) string { return `{"command":"render","payload":1` + fields + `}` }
	list := func(items ...string) string { return `{"tasks":[` + strings.Join(items, ",") + `]}` }
	var questions []question
	for _, body := range brokenBodies(list(item(""))) {
		questions = append(questions, post("/tasks/batch", body))
	}
	for _, items := range [][]string{
		{}, {item(""), item(`,"priority":3`)}, {item(""), item(""), item("")}, {item(""), item(""), item(""), item("")}, {item(""), `null`}, {item(""), `{}`}, {item(""), `5`}, {`{"command":"render"}`}, {`{"command":"render","payload":null}`}, {item(""), `{"command":"a b","payload":1}`, item(`,"runAt":"x"`)}, {item(""), `{"command":"cf-build","payload":1}`}, {item(`,"expiresAt":"x"`), item(`,"idempotencyKey":"k"`)}, {item(`,"priority":"x"`)}, {item(`,"delaySeconds":-1`), item(`,"maxDeferrals":4`)},
	} {
		questions = append(questions, post("/tasks/batch", list(items...)))
	}
	return append(questions, post("/tasks/batch", `{"tasks":null}`), post("/tasks/batch", `{"tasks":{}}`), post("/tasks/batch", `{"Tasks":[`+item("")+`]}`), ask("http.request", "POST", "/v1/codeq/tasks/batch", publishClaims, list(item(""))), ask("http.request", "POST", "/v1/codeq/tasks/batch", publishClaims, list(strings.Replace(item(""), "render", "orders", 1))))
}

func workerRequests() []question {
	routes := map[string][]string{
		"/tasks/claim":        {`{"commands":["render"],"leaseSeconds":30,"waitSeconds":5}`, `{"commands":["render",5]}`, `{"commands":"render"}`, `{"commands":null}`, `{"commands":[""]}`, `{"commands":["Render","render","cf-build"]}`, `{"leaseSeconds":-1}`, `{"waitSeconds":-1}`, `{"waitSeconds":31}`, `{"leaseSeconds":1.5}`, `{"LeaseSeconds":7}`},
		"/tasks/claim/batch":  {`{"commands":["render"],"count":2}`, `{"count":0}`, `{"count":-1}`, `{"count":3}`, `{"count":4}`, `{"count":"2"}`, `{"commands":["render"]}`, `{"count":1,"waitSeconds":5}`},
		"/tasks/t1/heartbeat": {`{"extendSeconds":60}`, `{"extendSeconds":-1}`, `{"extendSeconds":0}`, `{"extendSeconds":"60"}`, `{"extend":60}`},
		"/tasks/t1/progress":  {`{"progress":{"percent":50}}`, `{"progress":null}`, `{"progress":{"z":1.0,"a":"<b>"}}`, `{"progress":"` + repeated(4097) + `"}`, `{"other":1}`, `{"progress":1,"Progress":2}`},
		"/tasks/t1/abandon":   {`{"reason":"x"}`},
		"/tasks/t1/nack":      {`{"delaySeconds":5,"reason":"later"}`, `{"delaySeconds":-5}`, `{"retryable":false}`, `{"retryable":true}`, `{"retryable":null}`, `{"backoff":true}`, `{"backoff":true,"delaySeconds":5}`, `{"backoff":true,"retryable":false}`, `{"retryable":false,"delaySeconds":5}`, `{"retryable":"no"}`, `{"reason":"` + repeated(4097) + `"}`},
		"/tasks/t1/defer":     {`{"delaySeconds":5,"reason":"later"}`, `{"delaySeconds":-5}`, `{"delaySeconds":0}`, `{"delaySeconds":1.0}`},
		"/tasks/t1/cancel":    {`{"reason":"not <needed>"}`, `{"reason":5}`, `{"reason":"` + repeated(2000) + `"}`, `{"Reason":"x"}`},
	}
	var questions []question
	for _, path := range []string{"/tasks/claim", "/tasks/claim/batch", "/tasks/t1/heartbeat", "/tasks/t1/progress", "/tasks/t1/abandon", "/tasks/t1/nack", "/tasks/t1/defer", "/tasks/t1/cancel"} {
		bodies, token := routes[path], workerToken
		if path == "/tasks/t1/cancel" {
			token = adminToken
		}
		tried := append([]string{"", "null", "5", "{", bodies[0] + "x"}, bodies...)
		if path == "/tasks/claim" || path == "/tasks/claim/batch" || path == "/tasks/t1/progress" {
			tried = append(brokenBodies(bodies[0]), bodies...) // the three ways to read a body
		}
		for _, body := range tried {
			questions = append(questions, ask("http.request", "POST", "/v1/codeq"+path, token, body))
		}
		for _, token := range []string{tenantToken, strangers, subscribeClaims, reserved, otherWorker} {
			questions = append(questions, ask("http.request", "POST", "/v1/codeq"+path, token, bodies[0]))
		}
		for _, id := range []string{"t2", "t3", "t9", "a%20b"} {
			if other := strings.Replace(path, "/t1/", "/"+id+"/", 1); other != path {
				questions = append(questions, ask("http.request", "POST", "/v1/codeq"+other, token, bodies[0]))
			}
		}
	}
	return append(questions, ask("http.request", "POST", "/v1/codeq/tasks/t2/cancel", adminToken, `{"reason":"`+repeated(2000)+`"}`), ask("http.request", "POST", "/v1/codeq/tasks/t9/cancel", adminToken, `{"reason":"`+repeated(2000)+`"}`))
}

func resultRequests() []question {
	var questions []question
	for _, body := range brokenBodies(`{"status":"COMPLETED","result":{"a":1}}`) {
		questions = append(questions, work("/tasks/t1/result", body))
	}
	values := outcomes()
	for _, body := range append(values, `{"status":"COMPLETED","result":[]}`, `{"status":"COMPLETED","result":"x"}`, `{"status":"COMPLETED","result":{"n":12345678901234567890,"f":1.0,"e":1e2}}`, `{"status":"COMPLETED","result":{"n":1e400}}`, `{"status":"COMPLETED","result":{"s":"\ud83d","s":"<"}}`, `{"Status":"COMPLETED","RESULT":{"a":1}}`, `{"status":5}`, `{"status":"COMPLETED","artifacts":{}}`, `{"status":"COMPLETED","artifacts":[{"name":"a","contentBase64":"PGI+","contentType":"text/html"}]}`, `{"status":"COMPLETED","artifacts":[{"name":"a","contentBase64":"!"}]}`, `{"status":"COMPLETED","result":{"a":`+nested(4000)+`}}`, `{"status":"COMPLETED","result":{"a":`+nested(4300)+`}}`) {
		questions = append(questions, work("/tasks/t1/result", body), work("/tasks/batch/results", `{"results":[{"taskId":"t1",`+strings.TrimPrefix(body, "{")+`]}`))
	}
	one := `{"taskId":"t1","status":"COMPLETED","result":{}}`
	for _, body := range brokenBodies(`{"results":[` + one + `]}`) {
		questions = append(questions, work("/tasks/batch/results", body))
	}
	for _, items := range []string{``, one + `,` + one, one + `,` + one + `,` + one + `,` + one, `null`, `{"status":"COMPLETED"}`, `{"taskId":"","status":"COMPLETED"}`, `{"taskId":"t1"}`} {
		questions = append(questions, work("/tasks/batch/results", `{"results":[`+items+`]}`))
	}
	for _, id := range []string{"t2", "t3", "t9"} {
		questions = append(questions, work("/tasks/"+id+"/result", `{"status":"COMPLETED"}`), work("/tasks/batch/results", `{"results":[`+one+`,{"taskId":"`+id+`","status":"COMPLETED"}]}`), work("/tasks/"+id+"/result", `{"status":"FAILED"}`))
	}
	questions = append(questions, ask("http.request", "POST", "/v1/codeq/tasks/batch/results", otherWorker, `{"results":[`+one+`]}`), ask("http.request", "POST", "/v1/codeq/tasks/t1/result", otherWorker, `{"status":"COMPLETED"}`))
	return append(questions, ask("http.request", "POST", "/v1/codeq/tasks/batch/results", subscribeClaims, `{"results":[`+one+`]}`))
}

func queueRequests() []question {
	var questions []question
	for _, path := range []string{"/queues/render/pause", "/queues/render/resume"} {
		for _, body := range append(brokenBodies(`{"reason":"late"}`), `{"reason":5}`, `{"reason":"`+repeated(300)+`"}`, `{"reason":"a\u0000b"}`) {
			questions = append(questions, admin("POST", path, body))
		}
	}
	for _, path := range []string{"/queues/render/purge", "/queues/render/dlq/requeue"} {
		for _, query := range []string{"", "?state=ready", "?state=ready&limit=5", "?state=delayed&limit=5", "?state=inProgress&limit=5", "?state=dlq&limit=5", "?state=delayed&limit=0", "?state=dlq&limit=x", "?state=dlq&limit=1001", "?state=inProgress", "?state=completed", "?state=x", "?state=", "?limit=5", "?limit=x", "?limit=-1", "?limit=1&limit=2", "?limit=1000", "?limit=1001", "?unknown=1", "?STATE=ready", "?state=ready;limit=5", "?limit=%35", "?limit=+5", "?limit=05"} {
			questions = append(questions, admin("POST", path+query, ""))
		}
	}
	for _, body := range append(brokenBodies(`{"limit":5,"before":"2026-10-19T12:30:59Z"}`), `{"limit":0}`, `{"limit":-1}`, `{"limit":10001}`, `{"limit":"5"}`, `{"before":"x"}`, `{"before":"2026-10-19T12:30:59.5+03:00"}`, `{"before":""}`) {
		questions = append(questions, admin("POST", "/tasks/cleanup", body))
	}
	for _, command := range []string{"Render", "%20render%20", "%20", "a%2Fb", "orders:mail", "é", "a+b", "%ff", "a%FFB"} {
		questions = append(questions, admin("POST", "/queues/"+command+"/pause", ""), admin("GET", "/queues/"+command, ""), admin("GET", "/queues/"+command+"/tasks?state=ready", ""))
	}
	for _, id := range []string{"t1", "t2", "t3", "t9", "a%20b"} {
		questions = append(questions, admin("POST", "/tasks/"+id+"/requeue", ""), admin("DELETE", "/tasks/"+id, ""))
	}
	return append(questions, ask("http.request", "DELETE", "/v1/codeq/admin/tasks/t1", strangers, ""))
}

func administrationRequests() []question {
	return concat(upserts(), scheduleRequests(), deletions(), moreOfAdministration())
}

func upserts() []question {
	policies := somePolicies()[:12]
	var questions []question
	for _, body := range append(brokenBodies(`{"priorityTiers":[0],"maxAttempts":5}`), policies...) {
		questions = append(questions, admin("PUT", "/topics/new", body))
	}
	for _, body := range append(policies, `{"priorityTiers":[0,5],"maxAttempts":5}`) {
		questions = append(questions, admin("PUT", "/topics/orders", body))
	}
	for _, body := range append(brokenBodies(`{"priorityTiers":[0],"maxAttempts":5,"filter":{"metadata":{"a":"b"}}}`), `{"filter":{"metadata":{"a":"b"}}}`) {
		questions = append(questions, admin("PUT", "/topics/orders/subscriptions/new", body))
	}
	for _, filter := range []string{`"filter":null`, `"filter":{}`, `"filter":{"metadata":{}}`, `"filter":{"metadata":{"a":5}}`, `"filter":{"metadata":{"a":"b","b":"<c>"}}`, `"filter":{"other":1}`, `"filter":[]`, `"Filter":{"metadata":{"a":"b"}}`} {
		questions = append(questions, admin("PUT", "/topics/orders/subscriptions/new", `{"priorityTiers":[0],"maxAttempts":5,`+filter+`}`))
	}
	for _, body := range []string{`{"priorityTiers":[0,5],"maxAttempts":5}`, `{"priorityTiers":[0,5]}`, `{"priorityTiers":[0,5],"maxAttempts":5,"filter":{"metadata":{"a":"b"}}}`} {
		questions = append(questions, admin("PUT", "/topics/orders/subscriptions/mail", body), admin("PUT", "/topics/none/subscriptions/mail", body))
	}
	return questions
}

func scheduleRequests() []question {
	specs := someSpecs()
	var questions []question
	for _, body := range append(brokenBodies(specs[3]), specs...) {
		questions = append(questions, admin("PUT", "/schedules/new", body))
	}
	for _, body := range append(specs[:6:6], `{"cron":"0 3 * * *","timezone":"UTC","command":"render","payload":{"n":1}}`, `{"cron":"0 3 * * *","timezone":"UTC","command":"render","payload":{"n":2}}`, `{"cron":"0 3 * * *","timezone":"UTC","command":"render","payload":{"n":1},"paused":true}`) {
		questions = append(questions, admin("PUT", "/schedules/nightly", body))
	}
	return questions
}

func deletions() []question {
	var questions []question
	for _, query := range []string{"", "&purge=true", "&purge=false", "&purge=1", "&purge=x", "&purge=", "&purge", "&Purge=true", "&purge=true&purge=false", "&x=1"} {
		questions = append(questions, admin("DELETE", "/topics/orders/subscriptions/mail?deletionPolicy=Delete"+query, ""))
	}
	for _, query := range []string{"", "?purge=true", "?deletionPolicy=delete", "?deletionPolicy=", "?deletionpolicy=Delete", "?deletionPolicy=Delete&deletionPolicy=x", "?deletionPolicy=Delete"} {
		for _, path := range []string{"/topics/orders", "/topics/empty", "/topics/none", "/topics/Orders", "/topics/orders/subscriptions/none", "/topics/none/subscriptions/mail", "/topics/orders/subscriptions/A"} {
			questions = append(questions, admin("DELETE", path+query, ""))
		}
	}
	for _, scope := range []string{"codeq:topics:manage", "codeq:topics:manage codeq:queues:manage"} {
		for _, query := range []string{"?deletionPolicy=Delete", "?deletionPolicy=Delete&purge=true"} {
			questions = append(questions, ask("http.request", "DELETE", "/v1/codeq/admin/topics/orders/subscriptions/mail"+query, `{"sub":"w1","tid":"acme","scope":"`+scope+`"}`, ""))
		}
	}
	return questions
}

func moreOfAdministration() []question {
	var questions []question
	for _, path := range []string{"/topics/none", "/topics/orders/subscriptions/mail", "/topics/orders/subscriptions/none", "/topics/none/subscriptions", "/schedules/none", "/schedules/build"} {
		questions = append(questions, admin("GET", path, ""))
	}
	questions = append(questions, admin("POST", "/schedules/none/run", ""), admin("POST", "/schedules/build/run", ""), ask("http.request", "POST", "/v1/codeq/admin/schedules/build/run", `{"sub":"root","tid":"acme","scope":"codeq:schedules:manage","eventTypes":["cf-build"]}`, ""))
	return append(questions, admin("DELETE", "/schedules/nightly", ""), admin("GET", "/schedules/nightly", ""), admin("POST", "/schedules/nightly/run", ""), admin("POST", "/schedules/nightly/run", "x"), admin("POST", "/callbacks/evt-0011223344556677-t2/redeliver", ""), admin("POST", "/callbacks/x/redeliver", ""), admin("POST", "/callbacks/evt-8899aabbccddeeff-t3/redeliver", ""), admin("POST", "/callbacks/evt-0011223344556677-t3/redeliver", ""), admin("POST", "/queues/parse/pause", ""), admin("POST", "/queues/parse/resume", ""), ask("http.request", "POST", "/v1/codeq/admin/schedules/nightly/run", reserved, ""))
}

func listRequests() []question {
	queries := []string{"", "?limit=5", "?limit=0", "?limit=-1", "?limit=x", "?limit=", "?limit=1000", "?limit=1001", "?limit=99999999999999999999", "?limit=5&limit=6", "?cursor=abc", "?cursor=", "?cursor=a%00b", "?limit=5&cursor=abc", "?unknown=1", "?Limit=5", "?limit=5;cursor=x", "?%zz=1", "?limit=%zz"}
	more := map[string][]string{
		"/queues":              {"?prefix=ren", "?paused=true", "?tenant=acme", "?tenantId=acme", "?allTenants=true"},
		"/queues/render":       {"?state=x"},
		"/queues/render/tasks": {"?state=ready", "?state=inProgress&limit=3", "?state=x", "?state=completed", "?metadata.order=42", "?metadata.order=42&metadata.kind=new", "?metadata.order=42&metadata.order=43", "?metadata.=x", "?metadata=x", "?metadata.a%2Eb=c%26d", "?metadata.a=", "?Metadata.a=b"},
		"/callbacks":           {"?state=failed", "?state=pending", "?state=x", "?state="},
		"/audit":               {"?since=2026-10-19T12:30:59Z", "?since=2026-10-19T12:30:59.5-03:00", "?since=x", "?since=2026-10-19", "?until=2026-10-19T12:30:59Z", "?since=2026-10-19T12:30:59Z&until=2026-10-19T12:30:58Z", "?action=topic.upsert", "?action=x", "?actor=root", "?target=RENDER", "?tenant=*", "?allTenants=true", "?tenantId=other"},
		"/topics":              nil, "/schedules": nil, "/topics/orders": nil, "/topics/orders/subscriptions": nil,
	}
	var questions []question
	for _, path := range []string{"/queues", "/queues/render", "/queues/render/tasks", "/callbacks", "/audit", "/topics", "/schedules", "/topics/orders", "/topics/orders/subscriptions"} {
		for _, query := range append(queries, more[path]...) {
			questions = append(questions, admin("GET", path+query, ""))
		}
		for _, query := range queries[1:] {
			if state := map[string]string{"/queues/render/tasks": "ready", "/callbacks": "failed"}[path]; state != "" {
				questions = append(questions, admin("GET", path+"?state="+state+"&"+query[1:], ""))
			}
		}
	}
	for _, token := range []string{tenantToken, adminToken, strangers, publishClaims, subscribeClaims, reserved, operatorToken} {
		for _, path := range []string{"/tasks/t1", "/tasks/t2", "/tasks/t1/result", "/tasks/t2/result", "/tasks/t3/result", "/tasks/t9/result", "/whoami", "/raft/status", "/admin/audit", "/admin/audit?tenant=*", "/admin/queues", "/admin/queues?allTenants=true", "/admin/queues?allTenants=false", "/admin/queues?allTenants=x", "/admin/audit?allTenants=true", "/admin/audit?allTenants=", "/admin/topics", "/admin/topics/orders/subscriptions", "/admin/schedules", "/admin/callbacks?state=failed", "/admin/queues/render/tasks?state=ready"} {
			questions = append(questions, ask("http.request", "GET", "/v1/codeq"+path, token, ""))
		}
	}
	for _, claims := range []string{`{"sub":"w1","email":"w1@acme.example","tid":"acme","role":"admin","scope":"codeq:claim x","eventTypes":["*","cf-build"],"exp":1792411500.5}`, `{"sub":"Single"}`, `{"tid":"acme","eventTypes":[]}`, `{"tid":"Not Valid"}`} {
		questions = append(questions, ask("http.request", "GET", "/v1/codeq/whoami", claims, ""))
	}
	for _, path := range []string{"/queues?", "/queues?allTenants=true&", "/queues/render/tasks?state=ready&", "/queues/render/tasks?state=dlq&", "/queues/render/tasks?state=delayed&", "/queues/render/tasks?state=completed&", "/queues/render/tasks?state=inProgress&", "/callbacks?state=failed&", "/callbacks?state=pending&", "/audit?", "/audit?action=queue.purge&", "/audit?allTenants=true&", "/topics?", "/schedules?", "/topics/orders/subscriptions?"} {
		questions = append(questions, pages(operatorToken, path)...)
	}
	// A tenant that has one task and nothing else.
	for _, path := range []string{"/topics", "/topics/orders", "/topics/orders/subscriptions", "/topics/orders/subscriptions/mail", "/schedules", "/schedules/nightly", "/queues", "/queues/parse", "/queues/parse/tasks?state=ready", "/queues/render/tasks?state=ready", "/callbacks?state=failed", "/audit"} {
		questions = append(questions, ask("http.request", "GET", "/v1/codeq/admin"+path, otherAdmin, ""))
	}
	return append(questions, strangeRoutes()...)
}

// pages asks for a listing one by one, each time with the cursor of the answer before, and then
// once with a cursor of another tenant.
func pages(token, path string) []question {
	token = strings.Replace(token, "codeq:operator", "codeq:operator codeq:admin", 1)
	first := ask("http.request", "GET", "/v1/codeq/admin"+path+"limit=1", token, "")
	questions := []question{first}
	for next := first; len(questions) < 9; questions = append(questions, next) {
		cursor := cursorIn(next)
		if cursor == "" {
			break
		}
		next = ask("http.request", "GET", "/v1/codeq/admin"+path+"limit=1&cursor="+cursor, token, "")
		if len(questions) == 1 {
			questions = append(questions, ask("http.request", "GET", "/v1/codeq/admin"+path+"cursor="+cursor, strings.Replace(token, "acme", "other", 1), ""))
		}
	}
	return questions
}

// cursorIn returns the cursor that the answer to a question gives for the next page.
func cursorIn(q question) string {
	answer := must(ops.Ask(q.op, q.in))
	var page struct {
		NextCursor string `json:"nextCursor"`
	}
	if err := json.Unmarshal(answer.Fields[1], &page); err != nil {
		panic(err)
	}
	return page.NextCursor
}

func errorCases() []question {
	questions := []question{ask("error.table")}
	for _, code := range append(domain.ErrorCodes(), "", "no_such_code") {
		questions = append(questions, ask("error.answer", code, "why <b>", 0, "Bearer x"), ask("error.answer", code, "", int64(1500_000_000), ""))
	}
	for _, wait := range []int64{-1, 1, 999_999_999, 1_000_000_000, 1_000_000_001, 3600_000_000_000} {
		questions = append(questions, ask("error.answer", "rate_limited", fmt.Sprintf("wait %d", wait), wait, ""))
	}
	return questions
}

// strangeRoutes are paths and methods that the API does not have, or writes in another way.
func strangeRoutes() []question {
	var questions []question
	for _, path := range []string{"", "/", "/v1", "/v1/codeq", "/v1/codeq/", "/v1/codeq/tasks", "/v1/codeq/tasks/", "/v1/codeq/Tasks", "/v1/codeq//tasks", "/v1/codeq/tasks/t1/", "/v1/codeq/tasks//result", "/v1/codeq/admin", "/v1/codeq/admin/queues/", "/v1/codeq/tasks/a%2Fb", "/v1/codeq/tasks/%2e%2e", "/v1/codeq/tasks/../whoami", "/v2/codeq/tasks"} {
		for _, method := range []string{"GET", "POST", "PATCH"} {
			questions = append(questions, ask("http.request", method, path, adminToken, ""))
		}
	}
	return append(questions, ask("http.request", "HEAD", "/v1/codeq/whoami", adminToken, ""), ask("http.request", "OPTIONS", "/v1/codeq/tasks", adminToken, ""), ask("http.request", "DELETE", "/v1/codeq/tasks/t1", adminToken, ""))
}
