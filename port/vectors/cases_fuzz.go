//nolint:goconst,prealloc // the cases are a table.
package main

// fuzzSeeds are the seeds of the fuzz targets of the server, as questions to the
// operations that call the same functions. Every one is a case of a subject. Two hosts
// and a tenant have other names here, which change nothing.
func fuzzSeeds() map[string][]question {
	const self, peer, second = "http://codeq-0:8080", "http://codeq-1:8080", "https://codeq-2:8443/prefix"
	// #nosec G101 -- a URL that is refused because it has a password
	const long, secret = "http://codeq-1.queue.svc.cluster.local:8080", "http://user:pw@codeq-1:8080"
	var targets, idempotency, rules, creates []question
	for _, pair := range [][2]string{{long, long}, {peer, peer + "/"}, {peer, "http://attacker.example"}, {secret, secret}, {second, second}, {"", ""}} {
		targets = append(targets, ask("forward.target", self, pair[0], pair[1], "/v1/codeq/tasks?x=1"))
	}
	for _, key := range [][3]string{{"acme", "invoices", "order-42"}, {"a", "b-c", "d"}, {"a-b", "c", "d"}, {"acme", "k", "k"}, {"acme-k", "k", "k"}, {"acme", "topic-a", "order-42"}, {"acme", "topic-b", "order-42"}, {"t", "e", "x"}} {
		idempotency = append(idempotency, ask("idempotency.tenant", key[0], key[2]), ask("idempotency.binding", key[0], key[1], key[2]))
	}
	for _, rule := range [][2]string{{"* * * * *", "UTC"}, {"*/5 9-17 * * 1-5", "America/Sao_Paulo"}, {"0 0 31 2 *", "UTC"}, {"@every 1s", ""}, {"", "UTC"}, {"* * * * *", "Not/AZone"}, {"60 24 32 13 8", "UTC"}, {"0 0 * * 7", "UTC"}, {"0 0 * * 0,7", ""}, {"30 4 * * 5-7", "Europe/Lisbon"}, {"0 0 1 * fri-7/2", "UTC"}, {"0 0 * * 7/2", "UTC"}, {"0 0 * * */7", "UTC"}, {"TZ=UTC", "UTC"}, {"CRON_TZ=UTC 0 0 * * 7", "UTC"}} {
		rules = append(rules, ask("cron.closest", rule[0], rule[1]), ask("cron.next", rule[0], rule[1], "2026-03-08T06:59:30Z", 3))
	}
	for _, at := range []string{"", "2026-10-19T12:30:59.123456789Z", "2026-10-19T12:30:59-03:00", "bad", "0001-01-01T00:00:00Z", "2026-99-19T12:30:59Z"} {
		creates = append(creates, post("/tasks", `{"command":"render","payload":1,"expiresAt":"`+at+`"}`))
	}
	return map[string][]question{
		"FuzzCanonicalPayload":                               each("json.payload", `{"large":9007199254740993}`, `[0.1234567890123456789,9223372036854775807]`, `true`, `null`, `{`, `{} {}`),
		"FuzzClaimWaitSeconds":                               each("forward.claim_wait", `{"waitSeconds":10}`, `{"waitSeconds":-1}`, `{"waitSeconds":1e9}`, `[]`, ``),
		"FuzzForwardTarget":                                  targets,
		"FuzzIdempotencyKeyForms, FuzzStorageIdempotencyKey": idempotency,
		"FuzzParseCron":                                      rules,
		"FuzzCreateExpiryContext":                            creates,
		"FuzzResolveTenantID":                                each("token.tenant", `{"tid":"payments","tenantId":"payments","sub":"payments"}`, `{"tid":"payments","tenantId":"analytics","sub":"fallback"}`, `{"sub":"single-tenant"}`),
		"FuzzRead": each("key.read_queue", queueKey("render", "acme", "pending", "\x05/"+eight(1)+"/", "t1"), queueKey("pending", "pending", "pending", "\x00/"+eight('/')+"/", "t1"),
			queueKey("delayed", "acme", "delayed", eight(1700000000)+"/", "t1"), queueKey("a/b/delayed", "acme", "dlq", "", "t1"), queueKey("jobs", "eu", "delayed", "acme/dlq/", "t1"), "codeq/q/pending/", "codeq/q//", queueKey("done", "done", "done", eight(1700000000)+"/", "t1")),
	}
}
