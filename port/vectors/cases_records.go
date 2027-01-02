//nolint:goconst // the cases are a table.
package main

import (
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// aLargeNumber is the record of a result whose numbers no double can hold as they are written.
const aLargeNumber = `{"taskId":"t1","status":"COMPLETED","result":{"n":12345678901234567890,"f":1.0,"e":1e21},"completedAt":"2026-10-19T12:00:00Z"}`

func recordCases() []question {
	tasks := someTasks()
	var questions []question
	for _, kind := range kindsOfTasks {
		questions = append(questions, ask("record.task", tasks[kind]))
	}
	texts := map[string][]string{
		"record.task":         {`{}`, `null`, `{"id":"a\u2028<b>&\b\f\u007f","payload":"\ud83d","error":"😀"}`, `{"metadata":{},"recipients":[],"attemptLog":[],"progress":null}`, `{"progress":{ "a" : [ 1.0, "<b>" ] }}`, `{"recipients":[[],["a"]],"deadLetter":{}}`, `{"createdAt":"2026-10-19T12:30:59.100000000-03:00"}`, "{\"id\":\"t1\",\"payload\":\"\\\"\xff\\\"\",\"metadata\":{\"k\":\"\xc3\"},\"error\":\"a\xe2\x80\"}"},
		"record.result":       {`{}`, `{"taskId":"t1","status":"COMPLETED","result":{"b":1,"a":{"d":1e21,"c":[null,true,0.1]}},"completedAt":"2026-10-19T12:00:00Z"}`, `{"status":"FAILED","error":"a<b>\u2028","artifacts":[{"name":"a","url":"u?a&b"}]}`, aLargeNumber, `{"result":{}}`, "{\"result\":{\"\xff\":\"\xfe\"}}", `{"artifacts":[]}`, `{"artifacts":[{}]}`},
		"record.queue_stats":  {`{}`, `{"command":"render","tenantId":"acme","ready":1,"delayed":2,"inProgress":3,"dlq":4,"readyByPriority":[{"priority":9,"count":1}],"inFlight":3,"maxInFlight":0,"tenantInFlight":0,"maxDispatchPerSecond":0.5,"throttled":true,"parked":1,"held":2,"paused":true,"pausedAt":"2026-10-19T12:00:00Z","pausedBy":"root"}`, `{"inFlight":0}`, `{"readyByPriority":[]}`},
		"record.pause":        {`{}`, `{"paused":true,"pausedAt":"2026-10-19T12:00:00.5Z","pausedBy":"<root>","pauseReason":"a&b"}`, `{"paused":false,"pausedBy":"x"}`},
		"record.topic":        {`{}`, `{"topicId":"acme.orders","tenantId":"acme","topicName":"orders","version":1}`, `{"policy":{"priorityTiers":[2,1],"retry":{},"visibilityFloor":"2026-10-19T12:00:00Z","absoluteExpiry":true,"maxConsumers":3,"retentionSeconds":1,"dlqRetentionSeconds":2,"maxDispatchPerSecond":0.5,"dispatchBurst":2,"maxInFlightPerKey":1,"ordered":true}}`, `{"policy":{"priorityTiers":[],"maxDispatchPerSecond":100000.0}}`, `{"policy":{"maxDispatchPerSecond":1e-7}}`},
		"record.subscription": {`{}`, `{"name":"mail","command":"orders:mail","filter":{"metadata":{"z":"1","a":"<2>"}},"version":2}`, `{"filter":{}}`},
		"record.schedule":     {`{}`, `{"scheduleId":"acme.nightly","spec":{"cron":"* * * * *","timezone":"UTC","command":"render","payload":{"b":"<1>", "a":2.0},"priority":1,"maxAttempts":2,"webhook":"https://x?a&b","paused":true,"jitterSeconds":3,"catchUp":{"policy":"all"},"overlap":"skip"},"version":1,"nextRunAt":"2026-10-19T12:00:00Z","lastRunAt":"2026-10-19T11:00:00Z","lastTaskId":"t1","catchUpRuns":1,"recentRuns":[{"slot":"2026-10-19T12:00:00Z","firedAt":"2026-10-19T12:00:01Z","taskId":"t1","outcome":"fired"},{"outcome":"refused","error":"<x>"}]}`, `{"nextRunAt":"0001-01-01T00:00:00Z","recentRuns":[],"spec":{"payload":null,"catchUp":{}}}`},
		"record.delivery":     {`{}`, `{"id":"evt-1","contentUntil":"0001-01-01T00:00:00Z","lastAttemptAt":"2026-10-19T12:00:00Z","lastError":"<x>","attempts":1,"roundAttempts":1,"traceParent":"p","traceState":"s","tenantId":"acme"}`},
		"record.audit":        {`{}`, `{"id":"e1","at":"2026-10-19T12:00:00Z","tenantId":"acme","actor":"<root>","action":"topic.upsert","target":"orders","requestId":"r","outcome":"refused","code":"x","versionBefore":1,"versionAfter":2,"detail":{"z":1,"a":"<b>","m":true}}`, `{"detail":{}}`},
		"record.absolute":     {`{}`, `{"id":"t1","tenantId":"acme","topicId":"acme.render","hash":"00","createdAt":"2026-10-19T12:00:00Z","expiresAt":"2026-10-19T13:00:00Z","retiredAt":"2026-10-19T13:00:00Z","replayUntil":"2026-10-20T13:00:00Z"}`},
		"record.marker":       {`{}`, `{"formatVersion":3,"numShards":2,"shardIndex":0,"clusterId":"c1","createdBy":"v1 <x>","restored":{"clusterId":"c0","index":5,"term":2}}`, `{"restored":{}}`},
		"record.history":      {`{}`, `{"began":7,"losses":["l1"],"stayed":["a"],"phase":"recovering"}`, `{"losses":[]}`},
		"record.recovery":     {`{}`, `{"lost":["b"],"ends":[{"index":1,"term":2}],"at":"2026-10-19T12:00:00Z"}`, `{"lost":[]}`},
	}
	for _, op := range []string{"record.task", "record.result", "record.queue_stats", "record.pause", "record.topic", "record.subscription", "record.schedule", "record.delivery", "record.audit", "record.absolute", "record.marker", "record.history", "record.recovery"} {
		questions = append(questions, each(op, texts[op]...)...)
	}
	full := tasks["full"]
	// Halves of a surrogate pair, and bytes that are no UTF-8, in what a client has sent.
	for _, payload := range []string{`\ud83d\u0041`, `\ud83dA`, `\ud83d\ud83d\ude00`, `\ud83d\ud83d`, `\udc00`, `\uD83D\uDE00`, `\uD83Dx\uDE00`, `\\ud83d`, `\\\ud83d`, `\ud83d\\u0041`, "\xed\xa0\xbd", "\\n\xed\xa0\xbd", "\\ud83d\xed\xa0\xbd", "\\\"\xff\\\""} {
		questions = append(questions, ask("record.task", `{"payload":"`+payload+`"}`), ask("record.result", `{"status":"FAILED","error":"`+payload+`"}`))
	}
	questions = append(questions, ask("record.delivery", callback.NewDelivery(callback.NewEvent("evt-0011223344556677-t1", &full, "", nil, noon), &full, noon)))
	return append(questions, traceCases()...)
}

func traceCases() []question {
	const trace, span = "0af7651916cd43dd8448eb211c80319c", "b7ad6b7169203331"
	parents := []string{"", "x", "00-" + trace + "-" + span + "-01", "00-" + trace + "-" + span + "-00", "00-" + trace + "-" + span + "-03", "00-" + trace + "-" + span + "-ff", " 00-" + trace + "-" + span + "-01 ", "00-" + strings.ToUpper(trace) + "-" + span + "-01", "00-" + strings.Repeat("0", 32) + "-" + span + "-01", "00-" + trace + "-" + strings.Repeat("0", 16) + "-01", "01-" + trace + "-" + span + "-01", "01-" + trace + "-" + span + "-01-more", "00-" + trace + "-" + span + "-01-more", "ff-" + trace + "-" + span + "-01", "00-" + trace + "-" + span, "00-" + trace[1:] + "-" + span + "-01", "00_" + trace + "_" + span + "_01", "00-" + trace + "-" + span + "-1", "00-" + trace + "-" + span + "-0g"}
	states := []string{"", "k=v", "a=1,b=2", "a=1,a=2", " a=1 , b=2 ", "x", "K=v", "a=", "=v", "t@v=1", "a=b=c", "a=é", "a=1,,b=2", "k=" + repeated(256), "k=" + repeated(257)}
	var questions []question
	for _, parent := range parents {
		questions = append(questions, ask("trace.parent", parent, ""), ask("trace.parent", parent, "k=v"))
	}
	for _, state := range states {
		questions = append(questions, ask("trace.parent", parents[2], state))
	}
	entries := make([]string, 33)
	for i := range entries {
		entries[i] = "k" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + "=1"
	}
	return append(questions, ask("trace.parent", parents[2], strings.Join(entries[:32], ",")), ask("trace.parent", parents[2], strings.Join(entries, ",")))
}

// fact is what ops.audit.close reads.
type fact struct {
	What   string `json:"what"`
	Name   string `json:"name,omitempty"`
	Number int64  `json:"number,omitempty"`
	After  int64  `json:"after,omitempty"`
	Text   string `json:"text,omitempty"`
	Truth  bool   `json:"truth,omitempty"`
}

func auditCases() []question {
	subject := audit.Subject{TenantID: someTenant, Actor: "root", Action: "topic.upsert", Target: "orders", RequestID: "r1"}
	facts := [][]fact{
		{},
		{{What: "unchanged"}},
		{{What: "versions", Number: 1, After: 2}},
		{{What: "versions", Number: 2, After: 2}},
		{{What: "count", Name: "purged"}},
		{{What: "count", Name: "purged", Number: 2}, {What: "count", Name: "purged", Number: 3}, {What: "count", Name: "requeued", Number: 1}},
		{{What: "handed_on"}},
		{{What: "applied"}},
		{{What: "applied"}, {What: "unchanged"}},
		{{What: "interrupted"}},
		{{What: "interrupted"}, {What: "count", Name: "deleted", Number: 1}},
		{{What: "announce"}},
		{{What: "announce"}, {What: "count", Name: "deleted", Number: 1}},
		{{What: "stage"}},
		{{What: "versions", Number: 1, After: 2}, {What: "stage"}},
		{{What: "unchanged"}, {What: "stage"}},
		{{What: "count", Name: "deleted", Number: 1}, {What: "stage"}},
		{{What: "text", Name: "reason", Text: "<late>"}, {What: "flag", Name: "paused", Truth: true}, {What: "text", Name: "empty"}, {What: "target", Text: "other"}},
	}
	codes := append([]string{""}, domain.ErrorCodes()...)
	var questions []question
	for _, list := range facts {
		for _, answer := range []audit.Answer{{}, {Code: "not_found"}, {Code: "invalid_request"}, {Code: "outcome_unknown"}, {Code: "internal"}, {Relayed: true}, {Cut: true}} {
			questions = append(questions, ask("audit.close", subject, list, true, noon, answer))
		}
		questions = append(questions, ask("audit.close", subject, list, false, noon.In(time.FixedZone("", 3600)), audit.Answer{}))
	}
	for _, code := range codes {
		questions = append(questions, ask("audit.close", subject, facts[0], true, noon, audit.Answer{Code: code}), ask("audit.close", subject, facts[5], true, noon, audit.Answer{Code: code}))
	}
	// The bounds of the texts are in characters.
	for _, text := range []string{repeated(128), repeated(129), repeated(200), repeated(201), repeated(256), repeated(257), strings.Repeat("é", 257), "a\xff\xfe", repeated(600)} {
		long := audit.Subject{TenantID: someTenant, Actor: text, Action: "x", Target: text, RequestID: text}
		questions = append(questions, ask("audit.close", long, []fact{{What: "text", Name: "reason", Text: text}}, true, noon, audit.Answer{}))
	}
	record := audit.Record{Action: "topic.upsert", Actor: "root", Target: "Orders"}
	for _, query := range []audit.Query{{}, {Action: "topic.upsert"}, {Action: "topic.delete"}, {Actor: "root"}, {Actor: "Root"}, {Target: "orders"}, {Target: "ORDERS"}, {Target: "order"}, {Actor: "root", Target: "x"}, {TenantID: "other"}, {Since: noon}} {
		questions = append(questions, ask("audit.selects", query, record))
	}
	return append(questions, ask("audit.actions"), ask("audit.selects", audit.Query{Target: "ß"}, audit.Record{Target: "ẞ"}), ask("audit.selects", audit.Query{Target: "K"}, audit.Record{Target: "k"}), ask("audit.selects", audit.Query{Target: "İ"}, audit.Record{Target: "i"}))
}
