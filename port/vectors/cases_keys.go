//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"encoding/base64"
	"encoding/binary"
	"math"
	"strings"
	"time"
)

// A queue that the cases about everything else use.
const (
	someCommand = "render"
	someTenant  = "acme"
	someID      = "01890a5d-ac96-774b-bcce-b302099a8057"
)

// namesOfQueues are commands and tenants whose spelling a key changes, or that look
// like a part of a key.
func namesOfQueues() []string {
	return []string{
		"render", "Render", "RENDER-PDF", "a/b", "a/pending/b", "pending", "/", "", "_", " render ", "ÉTÉ", "İstanbul", "ΟΔΟΣ", "ΑΣ Σ", "ß", "K", "ǅ", "Ⅷ", "😀", "a\x00b", "a\xffB", "\xff\xfe", "x.y:z",
	}
}

func queuesOfNames(d drawn) [][2]string {
	var queues [][2]string
	names := namesOfQueues()
	for _, name := range names {
		queues = append(queues, [2]string{name, someTenant}, [2]string{someCommand, name})
	}
	for range 30 {
		queues = append(queues, [2]string{pick(d, names...), pick(d, names...)})
	}
	return queues
}

func idsOfRecords() []string {
	return []string{someID, "t1", "", "a/b", "msg:sub", "UPPER", "_", "é", "a\x00b", "\xff", strings.Repeat("x", 128)}
}

func queueKeyCases() []question {
	d := seeded(10)
	var questions []question
	numbers := []uint64{0, 1, 47, 255, 256, 1_700_000_000, 1<<40 - 1, 1 << 40, math.MaxInt64, math.MaxUint64}
	for _, queue := range queuesOfNames(d) {
		cmd, tenant := queue[0], queue[1]
		questions = append(questions,
			ask("key.pending", cmd, tenant, d.IntN(10), pick(d, numbers...), someID),
			ask("key.in_progress", cmd, tenant, someID), ask("key.delayed", cmd, tenant, pick(d, numbers...), someID),
			ask("key.dlq", cmd, tenant, someID), ask("key.done", cmd, tenant, pick(d, numbers...), someID),
			ask("range.pending", cmd, tenant), ask("range.pending_priority", cmd, tenant, d.IntN(10)), ask("range.in_progress", cmd, tenant),
			ask("range.delayed", cmd, tenant), ask("range.delayed_until", cmd, tenant, pick(d, numbers...)), ask("range.dlq", cmd, tenant), ask("range.done", cmd, tenant),
			ask("key.queue_state", cmd, tenant), ask("cursor.of_queue", cmd, tenant),
			ask("hash.shard_of_concurrency_key", cmd, tenant, "customer-7", 8),
		)
	}
	for _, number := range numbers {
		questions = append(questions, ask("key.pending", someCommand, someTenant, 5, number, someID),
			ask("key.delayed", someCommand, someTenant, number, someID), ask("key.done", someCommand, someTenant, number, someID), ask("range.delayed_until", someCommand, someTenant, number))
	}
	for _, priority := range []int{-1, 0, 9, 10, 255, 256, 300} {
		questions = append(questions, ask("key.pending", someCommand, someTenant, priority, 7, someID), ask("range.pending_priority", someCommand, someTenant, priority))
	}
	for _, id := range idsOfRecords() {
		questions = append(questions, ask("key.pending", someCommand, someTenant, 0, 7, id), ask("key.in_progress", someCommand, someTenant, id),
			ask("key.delayed", someCommand, someTenant, 7, id), ask("key.dlq", someCommand, someTenant, id), ask("key.done", someCommand, someTenant, 7, id))
	}
	questions = append(questions, ask("range.ttl"), ask("range.lease"))
	return concat(questions, readKeyCases(d), noteCases(d))
}

// queueKey is a key of the queue index as it is stored. Order is what stands between
// the mark of the state and the ID.
func queueKey(command, tenant, state, order, id string) string {
	return "codeq/q/" + command + "/" + tenant + "/" + state + "/" + order + id
}

func eight(n uint64) string { return string(binary.BigEndian.AppendUint64(nil, n)) }

// readKeyCases begin with the seeds of FuzzRead.
func readKeyCases(d drawn) []question {
	keys := []string{
		queueKey("render", "acme", "pending", "\x05/"+eight(1)+"/", "t1"), queueKey("pending", "pending", "pending", "\x00/"+eight('/')+"/", "t1"),
		queueKey("delayed", "acme", "delayed", eight(1700000000)+"/", "t1"), queueKey("a/b/delayed", "acme", "dlq", "", "t1"),
		queueKey("jobs", "eu", "delayed", "acme/dlq/", "t1"), "codeq/q/pending/", "codeq/q//", queueKey("done", "done", "done", eight(1700000000)+"/", "t1"),
		"", "codeq/q/", "codeq/q", "codeq/tasks/t1", "codeq/q/render/acme/other/t1", "codeq/q/render/acme/dlq/", "codeq/q/render/acme/dlq/t1", "codeq/q/render/acme/inprog/t1",
		"codeq/q//acme/dlq/t1", "codeq/q/render//dlq/t1", "codeq/q/acme/dlq/t1", "codeq/q/render/_/dlq/t1", "codeq/q/render/a/b/dlq/t1", "codeq/q/a/pending/b/acme/dlq/t1",
		queueKey("render", "acme", "pending", "\x09/"+eight(1)+"/", "t1"), queueKey("render", "acme", "pending", "\x0a/"+eight(1)+"/", "t1"), queueKey("render", "acme", "pending", "\xff/"+eight(1)+"/", "t1"),
		queueKey("render", "acme", "pending", "\x05/"+eight(1), "t1"), queueKey("render", "acme", "pending", "\x05"+eight(1)+"/", "t1"), queueKey("render", "acme", "pending", "\x05/"+eight(1)+"/", ""),
		queueKey("render", "acme", "pending", "\x05/"+eight(1)+"/", "a/b"), queueKey("render", "acme", "pending", "//"+eight(0x2f2f2f2f2f2f2f2f)+"/", "t1"), queueKey("render", "acme", "pending", "\x05/"+eight(0x2f70656e64696e67)+"/", "t1"),
		queueKey("render", "acme", "delayed", eight(1<<40-1)+"/", "t1"), queueKey("render", "acme", "delayed", eight(1<<40)+"/", "t1"), queueKey("render", "acme", "delayed", eight(0x2f2f2f2f2f2f)+"/", "t1"),
		queueKey("render", "acme", "done", eight(0)+"/", "t1"), queueKey("render", "acme", "done", eight(math.MaxUint64)+"/", "t1"), queueKey("render", "acme", "done", "", "t1"),
		queueKey("render", "acme", "delayed", "", "t1"), queueKey("render", "acme", "pending", "", "t1"), queueKey("a/acme/dlq", "acme", "dlq", "", "t1"), queueKey("a", "pending", "delayed", eight(5)+"/", "t1"),
		queueKey("é", "acme", "dlq", "", "\xff"), queueKey("\xff", "\xfe", "inprog", "", "\x00"),
	}
	pieces := []string{"codeq/q/", "render", "acme", "_", "/", "/pending/", "/delayed/", "/inprog/", "/dlq/", "/done/", "\x05/", "\x00", eight(7), eight(0x2f646c712f2f2f2f), "t1", "a/b"}
	for range 250 {
		keys = append(keys, "codeq/q/"+strings.Join(some(3+d.IntN(8), func() string { return pick(d, pieces...) }), ""))
	}
	return concat(each("key.read_queue", keys...), each("key.read_queue_state",
		"codeq/admin/queues/acme/render", "codeq/admin/queues/_/render", "codeq/admin/queues/acme/a/b", "codeq/admin/queues/acme", "codeq/admin/queues/", "codeq/admin/queues", "codeq/admin/queues/acme/", "codeq/admin/queues//render", "codeq/admin/queues/acme/\ufffd", "codeq/admin/queues/acme/\xff", "codeq/q/render"))
}

func noteCases(d drawn) []question {
	questions := []question{
		ask("note.write", "", 0, 0, false), ask("note.write", "", 5, 9, true), ask("note.write", "k", 0, 0, false), ask("note.write", "k", -1, 0, false), ask("note.write", "customer-7", 3, 300, true),
		ask("note.write", "k", 127, 127, false), ask("note.write", "k", 128, 128, false), ask("note.write", "k", 1_000_000, uint64(math.MaxUint64), true), ask("note.write", "é\xff", 1, 1, false),
	}
	notes := []string{
		"", "\x01", "\x01\x00", "\x01\x00\x00", "\x01\x00\x00\x00", "\x01\x00\x00\x00k", "\x02\x00\x00\x00k", "\x00\x00\x00\x00k", "\x01\x01\x03\xac\x02customer-7", "\x01\xff\x00\x00k", "\x01\xfe\x00\x00k",
		"\x01\x00\xff\xff\xff\xff\x0f\x00k", "\x01\x00\x80\x00\x00k", "\x01\x00\x00\xff\xff\xff\xff\xff\xff\xff\xff\xff\x01k", "\x01\x00\x00\xff\xff\xff\xff\xff\xff\xff\xff\xff\x02k", "\x01\x00\x00\x80\x80\x80\x80\x80\x80\x80\x80\x80\x80\x01k",
		"\x01\x00\xa0\x8d\x06\x00k", "\x01\x00\xe8\x07\x00k", "\x01\x00\xe9\x07\x00k", "\x01\x00\x00\x80", "k", "\x01\x00\x00\x00\xff",
	}
	for range 40 {
		questions = append(questions, ask("note.write", d.name("abcXYZ-7", 12), d.IntN(2000), d.Uint64()>>d.IntN(64), d.IntN(2) == 0))
		notes = append(notes, "\x01"+string(some(1+d.IntN(8), func() byte { return byte(d.Uint32() & math.MaxUint8) })))
	}
	return concat(questions, each("note.read", notes...))
}

func recordKeyCases() []question {
	d := seeded(11)
	var questions []question
	for _, op := range []string{"key.task", "key.result", "key.idempotency", "key.lease", "key.schedule", "key.topic", "key.member", "key.absolute", "key.outbox_body"} {
		questions = append(questions, each(op, idsOfRecords()...)...)
	}
	questions = append(questions, ask("key.cluster"))
	for _, queue := range queuesOfNames(d) {
		questions = append(questions, ask("key.dedupe", queue[0], queue[1], "", "order-42"), ask("key.dedupe", queue[0], queue[1], "customer-7", "order-42"), ask("key.subscription", queue[1], "orders", queue[0]))
	}
	for _, key := range []string{"", "/", "a/b", "a\x00b", "é", strings.Repeat("k", 300)} {
		questions = append(questions, ask("key.dedupe", someCommand, someTenant, key, "x"), ask("key.dedupe", someCommand, someTenant, "x", key), ask("key.dedupe", someCommand, someTenant, "", key),
			ask("key.absolute_ref", someID, key), ask("key.absolute_topic", someTenant+"/"+key, someID))
	}
	for _, at := range []uint64{0, 1, 1_700_000_000, math.MaxUint64} {
		questions = append(questions, ask("key.ttl", at, someID), ask("key.ttl", at, "a/b"))
	}
	for _, prefix := range []string{"", "a", "a/", "a\xff", "\xff", "\xff\xff", "a\xfe", "codeq/", "codeq/tasks/", "codeq/q/", "a\xff\xff"} {
		questions = append(questions, ask("key.prefix_end", prefix))
	}
	keys := []string{"", "codeq/_cluster", "codeq/_cluster/", "codeq/admin/members/n1", "codeq/admin/members/", "codeq/admin/topics/x", "codeq/tasks/t1", "codeq/q/a/b/dlq/t", "codeq/ttl/x", "codeq/idempo/x", "codeq/dedupe/x", "codeq/absolute/x", "codeq/results/x"}
	return concat(questions, each("key.describes_cluster", keys...), each("key.absolute_refers", keys...), timedKeyCases(d))
}

// timedKeyCases are the keys with a time in them, and the ones that are read back.
func timedKeyCases(d drawn) []question {
	times := []string{"1970-01-01T00:00:00Z", "1969-12-31T23:59:59Z", "0001-01-01T00:00:00Z", "2026-10-19T12:30:59.123456789Z", "2026-10-19T12:30:59-03:00", "2262-04-11T23:47:16.854775807Z", "2262-04-11T23:47:16.854775808Z", "9999-12-31T23:59:59Z"}
	webhooks := []string{"https://hooks.example/a?b=c", "http://hooks.example:8080", "https://HOOKS.example", "::bad::", ""}
	var questions []question
	for _, at := range times {
		for _, tenant := range []string{someTenant, "", "_", "a/b"} {
			questions = append(questions, ask("key.audit", tenant, at, "e1"), ask("key.outbox_due", tenant, pick(d, webhooks...), at, pick(d, times...), someID+".completed"))
		}
		questions = append(questions, ask("key.outbox_content", at, someID+".completed"))
	}
	for _, tenant := range []string{someTenant, "", "_"} {
		questions = append(questions, ask("key.outbox_failed", tenant, someID, someID+".failed"), ask("key.outbox_state", tenant, "pending"), ask("key.outbox_state", tenant, "failed"), ask("key.outbox_state", tenant, ""))
	}
	due := "codeq/outbox/due/"
	return concat(questions, each("key.read_outbox_due",
		due+"acme/abcdef/"+eight(1_700_000_000_123)+"/"+eight(1_700_000_000_000)+"/"+someID, due+"_/abcdef/"+eight(0)+"/"+eight(math.MaxUint64)+"/e1", due+"acme/abcdef/"+eight(0x2f2f2f2f2f2f2f2f)+"/"+eight(0x2f)+"/e1",
		due+"acme/abcdef/"+eight(1)+"/"+eight(2)+"/", due+"acme", due,
	))
}

func cursorCases() []question {
	code := func(key string) string { return base64.RawURLEncoding.EncodeToString([]byte(key)) }
	var questions []question
	cursors := []string{
		"", "!", "AA==", "A", "_-", "+/", "YQ", "YR", "Y Q", "YQ\n", code("x"),
		code(queueKey("render", "acme", "pending", "\x05/"+eight(1)+"/", "t1")), code(queueKey("render", "acme", "pending", "\x09/"+eight(1)+"/", "t1")), code(queueKey("render", "acme", "pending", "\x0a/"+eight(1)+"/", "t1")),
		code(queueKey("render", "other", "pending", "\x05/"+eight(1)+"/", "t1")), code(queueKey("render", "acme", "dlq", "", "t1")), code(queueKey("render", "acme", "dlq", "", "")), code(queueKey("render", "acme", "delayed", eight(9)+"/", "t1")), code(queueKey("render", "acme", "inprog", "", "t1")),
	}
	for _, state := range []string{"ready", "delayed", "inProgress", "in_progress", "failed", "cancelled", "dlq", "completed", "", "READY"} {
		for _, cursor := range cursors {
			questions = append(questions, ask("cursor.tasks", "Render", someTenant, state, cursor))
		}
	}
	for _, cursor := range []string{"", "!", code("acme/render"), code("acme/"), code("acme"), code("/render"), code("other/render"), code("acme/a/b"), code("_/render"), code("acme/render") + "="} {
		for _, all := range []bool{false, true} {
			questions = append(questions, ask("cursor.queues", someTenant, all, cursor), ask("cursor.queues", "", all, cursor))
		}
	}
	for _, seen := range []string{"", "!", code(eight(1_700_000_000_000_000_000) + "/e1"), code(eight(5) + "/e1"), code(eight(5) + "/"), code(eight(5)), code(eight(5) + "x1"), code("short")} {
		for _, bounds := range [][2]string{{"", ""}, {"2023-11-14T22:13:20Z", ""}, {"", "2023-11-14T22:13:20Z"}, {"1960-01-01T00:00:00Z", "2300-01-01T00:00:00Z"}} {
			questions = append(questions, ask("cursor.audit", bounds[0], bounds[1], seen))
		}
	}
	return concat(questions, each("cursor.of_key", idsOfRecords()...), pagesOverShards())
}

func hashCases() []question {
	d := seeded(12)
	var questions []question
	keys := append(idsOfRecords(), some(100, func() string { return d.name("abcdefghijklmnopqrstuvwxyz0123456789-/", 40) })...)
	for _, key := range keys {
		questions = append(questions, ask("hash.shard", key, pick(d, 1, 2, 3, 4, 8, 16, 64, 1000)))
	}
	for range 60 {
		questions = append(questions, ask("hash.shard_of_concurrency_key", pick(d, namesOfQueues()...), pick(d, namesOfQueues()...), d.name("abcXYZ/é", 20), 1+d.IntN(32)))
	}
	for _, payload := range []string{"", "null", `{"a":1}`, "\x00", "é\xff"} {
		questions = append(questions, ask("hash.content", someCommand, payload), ask("hash.content", "", payload), ask("hash.content", "Render\x00", payload))
	}
	for _, name := range namesOfQueues() {
		questions = append(questions, ask("hash.topic_id", someTenant, name), ask("hash.schedule_id", someTenant, name), ask("hash.topic_id", name, "orders"), ask("hash.schedule_id", name, "nightly"))
	}
	for _, secret := range []string{"", "s3cret", "é\x00", strings.Repeat("k", 200)} {
		for _, body := range []string{"", `{"id":"e1"}`, "\xff\x00"} {
			for _, at := range []string{"2026-10-19T12:30:59.999Z", "1970-01-01T00:00:00Z", "1969-12-31T23:59:59.5Z"} {
				questions = append(questions, ask("hash.signature", secret, at, body))
			}
		}
	}
	return concat(questions, each("hash.destination", webhooks()...))
}

// idempotencyCases begin with the seeds of FuzzIdempotencyKeyForms and of
// FuzzStorageIdempotencyKey.
func idempotencyCases() []question {
	d := seeded(13)
	var questions []question
	for _, seed := range [][3]string{
		{"acme", "invoices", "order-42"},
		{"a", "b-c", "d"},
		{"a-b", "c", "d"},
		{"acme", "k", "k"},
		{"acme-k", "k", "k"},
		{"acme", "topic-a", "order-42"},
		{"acme", "topic-b", "order-42"},
		{"t", "e", "x"},
		{"", "", ""},
		{"acme", "", "k"},
		{"", "invoices", "k"},
		{"acme", "invoices", ""},
		{"acme", "invoices", "a\x00b"},
		{"acme", "invoices", "é\xff"},
		{"acme\x00", "x", "y"},
		{"ACME", "Invoices", "Key"},
	} {
		questions = append(questions, ask("idempotency.tenant", seed[0], seed[2]), ask("idempotency.binding", seed[0], seed[1], seed[2]), ask("idempotency.keyed", seed[1], seed[0], seed[2]),
			ask("idempotency.keyed", strings.ToUpper(seed[1]), seed[2], "acme\x00"+seed[0]), ask("idempotency.valid", seed[2]))
	}
	for range 60 {
		name := func() string { return d.name("abcXYZ-_/é", 10) }
		questions = append(questions, ask("idempotency.keyed", name(), name(), someTenant+"\x00"+name()), ask("idempotency.binding", name(), name(), name()))
	}
	for _, id := range []string{"acme.nightly", "", "a:b", "é"} {
		for _, slot := range []string{"2026-10-19T12:30:00Z", "2026-10-19T12:30:00-03:00", "1970-01-01T00:00:00Z", "1969-12-31T23:59:59Z", "2026-10-19T12:30:00.5Z"} {
			at := must(time.Parse(time.RFC3339Nano, slot))
			questions = append(questions, ask("idempotency.slot", id, at))
		}
	}
	return concat(questions, each("idempotency.read_slot", "", "x", "a@1", "schedule", "schedule:", "schedule:acme.nightly:1792423800", "schedule:acme.nightly:", "schedule:acme.nightly:x", "schedule:acme.nightly:-5", "schedule:a:b:5", "acme.nightly:1792423800",
		"codeq-schedule:acme.nightly:1792423800", "schedule\x00acme.nightly\x001792423800", "schedule/acme.nightly/1792423800"))
}

// webhooks are URLs that a policy, a host and a hash of it have to read alike.
func webhooks() []string {
	return []string{
		"https://hooks.example/a?b=c", "http://hooks.example", "http://hooks.example:80", "https://hooks.example:443/", "https://HOOKS.Example:443", "http://hooks.example:8080/x", "HTTPS://hooks.example", "https://user:pw@hooks.example/x",
		"https://hooks.example.", "http://127.0.0.1", "http://127.0.0.1:9000", "http://[::1]:9000/x", "http://[fe80::1%25en0]/", "http://[::ffff:10.0.0.1]/", "http://[::FFFF:0a00:1]/", "http://0x7f.1/", "http://2130706433/", "http://127.1/",
		"", "x", "/path", "//hooks.example/x", "ftp://hooks.example", "https://", "https:///x", "http:hooks.example", "https://:443", "https://hooks.example:", "https://hooks.example:x", "https://hooks.example:99999", "https://hooks.example:-1",
		"http://a b/", "http://a%20b/", "http://a%zz/", "http://[::1", "http://::1/", "http://[::1]x/", " https://hooks.example", "https://hooks.example ", "https://hooks.example/a b", "https://hooks.example/%zz", "https://hooks.example/\x00", "https://hooks.example/\x7f", "https://hooks.example\n",
		"https://é.example/", "https://xn--9ca.example/", "https://hooks_1.example/", "https://a..b/", "https://hooks.example#frag", "https://hooks.example?q", "https:hooks.example/x", "https://user@/x", "https://@hooks.example/", "https://a@b@c/", "ht!tp://x/", "1http://x/", "https://hooks.example\\@evil.example/", "javascript:alert(1)", "http://10.0.0.1", "http://169.254.169.254/latest", "http://192.168.1.1.", "https://\xff/",
	}
}

// pagesOverShards follow listings over several shards to their ends, and begin with cursors that
// no listing gave.
func pagesOverShards() []question {
	var questions []question
	for _, shards := range []string{`[]`, `[0]`, `[3]`, `[3,2]`, `[0,0,2]`, `[2,0,0]`, `[2,0,3,1]`, `[1,1,1,1,1,1,1,1,1,1,1]`} {
		for _, limit := range []int{0, 1, 2, 3, 5, 100} {
			cursor := ""
			for page := 0; page == 0 || cursor != "" && page < 12; page++ {
				question := ask("cursor.shards", shards, limit, cursor)
				questions = append(questions, question)
				fields := answersOf(question)
				cursor = string(fields[1])
			}
		}
	}
	code := func(text string) string { return base64.RawURLEncoding.EncodeToString([]byte(text)) }
	for _, cursor := range []string{"!", "e30", code(`{"p":"1"}`) + "=", code(`{"p":"1"}`), code(`{"p":"1","c":""}`), code(`{"p":"1","c":"1"}`), code(`{"P":"1","C":"1"}`), code(`{"p":"1","c":"1","x":5}`), code(`{"p":"1"} x`), code(`{"p":1}`), code(`{"p":"01"}`), code(`{"p":"9"}`), code(`{"p":"-1"}`), code(`{"p":"1","c":"x"}`), code(`{"p":"1","c":null}`), code(`null`), code(``), code("{\"p\":\"1\",\"c\":\"\xff\"}")} {
		questions = append(questions, ask("cursor.shards", `[2,3]`, 2, cursor))
	}
	return questions
}
