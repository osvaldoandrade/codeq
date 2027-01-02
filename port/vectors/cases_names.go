//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"math"
	"strings"
	"time"
)

// repeated is n times the letter a, for the bounds of a length.
func repeated(n int) string { return strings.Repeat("a", n) }

// someNames are names of every kind, valid and not.
func someNames() []string {
	names := []string{
		"", "a", "A", "0", "-", "_", ".", ":", "@", "+", "/", " ", "a ", " a", "a b", "a\tb", "a\n", "a\x00", "a\x7f", "\xff", "é", "ß", "日本", "😀", "a-", "-a", "a-b", "a--b", "a.b", "a_b", "a:b", "a:b:c", ":b", "a:", "a@b", "a+b", "a/b",
		"a%2Fb", "a*", "*", "render", "Render", "RENDER", "cf-build", "CF-build", "cf-", "cf", "invoice.created", "tasks/../x", "..", "a..b", "a\\b", "a\"b", "a'b", "a|b", "a,b", "a=b", "a~b", "a#b", "a?b", "a&b", "a<b", "null", "0123", "0-0",
		"acme", "acme-1", "1acme", "Acme", "acme_1", "acme.render", "acme.a:b", "K", "а", someID,
	}
	for _, n := range []int{2, 62, 63, 64, 128, 129, 200, 201, 256, 257} {
		names = append(names, repeated(n))
	}
	return names
}

func nameCases() []question {
	d := seeded(20)
	names := append(someNames(), some(60, func() string { return d.name("aZ09-_.:@+/ é", 12) })...)
	var questions []question
	for _, op := range []string{"name.task_id", "name.command", "name.worker", "name.message", "name.takes_messages", "name.split_subscription", "grant.reserved", "text.quote"} {
		questions = append(questions, each(op, names...)...)
	}
	for _, name := range names {
		questions = append(questions, ask("name.schedule", someTenant, name), ask("name.schedule", name, "nightly"), ask("name.topic", someTenant, name), ask("name.topic", name, "orders"), ask("name.message_topic", someTenant, name),
			ask("name.subscription", someTenant, "orders", name), ask("name.subscription", someTenant, name, "mail"))
	}
	questions = append(questions, ask("name.message_topic", "Acme", "orders"), ask("name.subscription", "Acme", "orders", "mail"))
	for _, text := range []string{"\a\b\f\n\r\t\v", "\u00a0", "\u00ad", "\u200b", "\u2028", "\ufeff", "\ufffd", "\U000e0001", "\U0010ffff", `"\`, "'", "`", "\x7f\x80\xc3", "é" + repeated(64), strings.Repeat("é", 65), repeated(63) + "é", repeated(64) + "\xff"} {
		questions = append(questions, ask("text.quote", text))
	}
	return concat(questions, []question{
		ask("name.subscription_queue", "orders", "mail"), ask("name.subscription_queue", "", ""), ask("name.subscription_queue", "a:b", "c"),
		ask("name.copy", "m1", "mail"), ask("name.copy", "", ""), ask("name.copy", "a:b", "c"),
	})
}

// metadataMaps are metadata around its limits: 16 entries, 64 bytes of a key and 256 of
// a value.
func metadataMaps() []map[string]string {
	sized := func(n int) map[string]string {
		entries := map[string]string{}
		for i := range n {
			entries["k"+strings.Repeat("x", i)] = "v"
		}
		return entries
	}
	maps := []map[string]string{nil, {}, {"": "v"}, {"k": ""}, {"order": "42"}, {"Order": "42"}, {"a b": "v"}, {"é": "ü"}, {"k": "a\x00b"}, {"k": "a\nb"}, {"k\n": "b"}, {"k": "<b>&"}, {"a=b": "c"}, {"a.b": "c"}, {"a-b_c": "c"}, {"a/b": "c"}, {"_k": "v"}, {"-k": "v"}, {"0": "v"}}
	for _, n := range []int{1, 8, 15, 16, 17, 32, 33} {
		maps = append(maps, sized(n))
	}
	for _, n := range []int{64, 65, 128, 129, 256, 257, 512, 513, 1024, 1025} {
		maps = append(maps, map[string]string{"k": repeated(n)}, map[string]string{repeated(n): "v"}, map[string]string{"k": strings.Repeat("é", n/2)})
	}
	return maps
}

func ruleCases() []question {
	var questions []question
	for _, metadata := range metadataMaps() {
		questions = append(questions, ask("rule.metadata", metadata), ask("rule.metadata_filter", metadata), ask("rule.requested", 0, metadata))
	}
	for _, n := range edges(0, 9, 50, 100, 200, 500, 1000, 10000) {
		questions = append(questions, ask("rule.priority", n), ask("rule.page_size", n), ask("rule.task_page_size", n), ask("rule.requested", n, map[string]string(nil)), ask("rule.concurrency", "", n), ask("rule.concurrency", "k", n))
	}
	for _, key := range append(someNames(), strings.Repeat("é", 64), strings.Repeat("é", 100), strings.Repeat("é", 101)) {
		questions = append(questions, ask("rule.concurrency", key, 1), ask("rule.concurrency", key, 0))
		questions = append(questions, ask("rule.create", key, "", "", "", ""), ask("rule.create", someCommand, "", key, "", ""), ask("rule.create", someCommand, "", "", key, ""), ask("rule.create", someCommand, "", "", "", key))
	}
	for _, url := range webhooks() {
		questions = append(questions, ask("rule.create", someCommand, url, "", "", ""))
	}
	states := []string{"", "ready", "pending", "delayed", "inprog", "inProgress", "in_progress", "inprogress", "dlq", "DLQ", "Ready", " ready", "completed", "COMPLETED", "failed", "cancelled", "canceled", "expired", "done", "x\"y", "é"}
	questions = append(questions, each("rule.queue_state", states...)...)
	return concat(questions, each("rule.outcome", outcomes()...), limitCases(), delayCases())
}

// edges are numbers around each of the bounds, and far from them.
func edges(bounds ...int) []int {
	numbers := []int{math.MinInt, math.MinInt32 - 1, math.MinInt32, -1000, -1, math.MaxInt32, math.MaxInt32 + 1, math.MaxInt}
	for _, bound := range bounds {
		numbers = append(numbers, bound-1, bound, bound+1)
	}
	return numbers
}

func outcomes() []string {
	return []string{
		`{}`, `{"status":""}`, `{"status":"COMPLETED"}`, `{"status":"completed"}`, `{"status":"FAILED"}`, `{"status":"FAILED","error":"boom"}`, `{"status":"FAILED","error":" "}`, `{"status":"FAILED","error":"","result":{"a":1}}`,
		`{"status":"COMPLETED","result":{}}`, `{"status":"COMPLETED","result":{"a":1}}`, `{"status":"COMPLETED","error":"late"}`, `{"status":"COMPLETED","result":{"a":1},"error":"late"}`, `{"status":"COMPLETED","result":null}`,
		`{"status":"PENDING"}`, `{"status":"IN_PROGRESS"}`, `{"status":"CANCELLED"}`, `{"status":"CANCELED"}`, `{"status":"EXPIRED"}`, `{"status":"X<y>"}`,
		`{"status":"COMPLETED","result":{},"artifacts":[]}`, `{"status":"COMPLETED","result":{},"artifacts":[{"name":"a","url":"https://x/a"}]}`, `{"status":"COMPLETED","result":{},"artifacts":[{"name":"a"}]}`, `{"status":"COMPLETED","result":{},"artifacts":[{"url":"https://x/a"}]}`,
		`{"status":"COMPLETED","result":{},"artifacts":[{"name":"","url":""},{"name":"b","url":"x"},{"name":"b","url":"y"}]}`, `{"status":"COMPLETED","result":{},"artifacts":[{"name":"a","url":" "}]}`, `{"status":"COMPLETED","result":{},"artifacts":[{"name":"a b","url":"ftp://x"}]}`,
	}
}

func limitCases() []question {
	var questions []question
	for _, limit := range []string{"body", "claim_lease", "extend_lease", "create_batch", "result_batch", "claim_batch", "interval", "ready", "tasks", "schedules", "topics", "subscriptions"} {
		for _, setting := range []int{0, 1, 60, 1000, -1} {
			for _, value := range []int{-1, 0, 1, 2, 59, 60, 61, 999, 1000, 1001} {
				questions = append(questions, ask("limit.check", limit, setting, value))
			}
		}
	}
	return questions
}

func delayCases() []question {
	now := time.Date(2026, 10, 19, 12, 30, 59, 500_000_000, time.UTC)
	runs := []time.Time{{}, now, now.Add(-time.Hour), now.Add(time.Nanosecond), now.Add(999 * time.Millisecond), now.Add(time.Minute), now.Add(time.Minute + time.Nanosecond), now.Add(61 * time.Second), now.Add(time.Hour).In(time.FixedZone("", -3*3600)), time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC), time.Date(1, 1, 1, 0, 0, 1, 0, time.UTC)}
	var questions []question
	for _, most := range []int{0, 60, 3600} {
		for _, delay := range []int{-1, 0, 1, 59, 60, 61, 3600, 3601, math.MaxInt32, math.MaxInt} {
			questions = append(questions, ask("limit.delay", most, delay, time.Time{}, now))
		}
		for _, run := range runs {
			questions = append(questions, ask("limit.delay", most, 0, run, now), ask("limit.delay", most, 5, run, now))
		}
	}
	return questions
}
