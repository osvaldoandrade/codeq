//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"slices"
	"strings"

	"github.com/osvaldoandrade/codeq/port/oracle/ops"
)

// kindsOfRoutes has a route behind each way to look at a token.
var kindsOfRoutes = [][2]string{
	{"POST", "/v1/codeq/tasks"}, {"POST", "/v1/codeq/tasks/t1/abandon"}, {"GET", "/v1/codeq/tasks/t1"}, {"GET", "/v1/codeq/whoami"}, {"GET", "/v1/codeq/raft/status"}, {"GET", "/v1/codeq/admin/topics/orders"},
}

// access asks about a request with these headers, and validators that say this.
func access(route [2]string, headers map[string]string, producer, worker string) question {
	return ask("http.access", route[0], route[1], headers, producer, worker, false, 0)
}

func bearer(more ...string) map[string]string {
	headers := map[string]string{"Authorization": "Bearer t"}
	for pair := range slices.Chunk(more, 2) {
		headers[pair[0]] = pair[1]
	}
	return headers
}

func accessCases() []question {
	return concat(headerCases(), validatorCases(), workerNameCases(), smallAccessCases(), routeCases())
}

func headerCases() []question {
	var questions []question
	for _, given := range []string{"", " ", "Bearer", "Bearer ", "Bearer  ", "Bearer  t", "bearer t", "BEARER t", "Bearer t more", "Bearer\tt", " Bearer t", "Basic t", "t", "Bearer,t", "Bearer \u00e9"} {
		for _, route := range kindsOfRoutes[:4] {
			questions = append(questions, access(route, map[string]string{"Authorization": given}, tenantToken, workerToken))
		}
	}
	return append(questions, access(kindsOfRoutes[0], map[string]string{}, tenantToken, workerToken), access([2]string{"GET", "/v1/codeq/no/such"}, map[string]string{}, tenantToken, workerToken))
}

// validatorCases has every pair of what the two validators can say about a token.
func validatorCases() []question {
	said := []string{"refused", "unavailable 1500000000", "unavailable 0", "none", tenantToken, adminToken, workerToken, `{"sub":"w1","tid":"acme"}`, `{"tid":"acme","eventTypes":["*"],"scope":"codeq:claim codeq:abandon"}`, `{"sub":"c","tid":"acme","scope":"codeq:topics:manage"}`, publishClaims, subscribeClaims, strings.Replace(subscribeClaims, `"generation":3`, `"generation":0`, 1), `{"tid":"Not Valid"}`}
	var questions []question
	for _, route := range kindsOfRoutes {
		for _, producer := range said {
			if producer == "none" {
				continue // no server starts like that
			}
			for _, worker := range said {
				_, strange := slices.BinarySearch([]string{"none", "refused"}, worker)
				if worker == producer || strange || strings.HasPrefix(worker, "unavail") || producer == "refused" {
					questions = append(questions, access(route, bearer(), producer, worker))
				}
			}
		}
	}
	return questions
}

func workerNameCases() []question {
	route := [2]string{"POST", "/v1/codeq/tasks/t1/abandon"}
	var questions []question
	for _, name := range []string{"w1", "w2", " w1 ", "W1", "a b", "w\u00e9", "w\x01", "", " ", repeated(128), repeated(129), repeated(256), repeated(257)} {
		questions = append(questions, access(route, bearer("X-Worker-Id", name), "refused", workerToken), access(route, bearer("X-Worker-Id", name), "refused", subscribeClaims))
	}
	return questions
}

// smallAccessCases are about the other headers, and about a tenant that sends too much.
func smallAccessCases() []question {
	const pause = "/v1/codeq/admin/queues/render/pause"
	var questions []question
	for _, role := range []string{"ADMIN", "admin", " Admin ", "USER", ""} {
		for _, allowed := range []bool{true, false} {
			for _, claims := range []string{tenantToken, `{"sub":"w1","tid":"acme","role":"USER"}`, publishClaims} {
				questions = append(questions, ask("http.access", "POST", pause, bearer("X-Role", role), claims, "refused", allowed, 0))
			}
		}
	}
	for _, id := range []string{"abc", " abc ", repeated(128), repeated(129), "a\"<b>"} {
		questions = append(questions, access([2]string{"POST", pause}, bearer("X-Request-Id", id), adminToken, "refused"))
	}
	const parent = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	for _, trace := range [][]string{{"Traceparent", parent}, {"Traceparent", parent, "Tracestate", "k=v"}, {"Tracestate", "k=v"}, {"Traceparent", "x"}} {
		questions = append(questions, access([2]string{"POST", "/v1/codeq/admin/schedules/nightly/run"}, bearer(trace...), adminToken, "refused"))
	}
	for _, length := range []string{"0", "1048576", "1048577", "99999999999"} {
		for _, path := range []string{"/v1/codeq/tasks", pause, "/v1/codeq/tasks/claim"} {
			questions = append(questions, access([2]string{"POST", path}, bearer("Content-Length", length), adminToken, workerToken))
		}
	}
	for _, path := range []string{"/tasks", "/tasks/batch", "/tasks/t1/cancel", "/topics/orders/publish", "/tasks/claim", "/tasks/claim/batch", "/tasks/t1/abandon", "/admin/schedules/nightly/run", "/admin/tasks/cleanup"} {
		for _, wait := range []int{1, 1_000_000_000, 1_000_000_001, 59_999_999_999} {
			questions = append(questions, ask("http.access", "POST", "/v1/codeq"+path, bearer(), adminToken, workerToken, false, wait))
		}
	}
	return questions
}

// scopes are those of an administrator, and those of a worker.
var scopes = []string{
	"codeq:queues:read", "codeq:queues:manage", "codeq:dlq:manage", "codeq:schedules:manage", "codeq:topics:manage", "codeq:tasks:cancel", "codeq:operator", "codeq:admin",
	"codeq:claim", "codeq:heartbeat", "codeq:abandon", "codeq:nack", "codeq:result",
}

// inPath are the names in the paths that stand for a parameter.
var inPath = strings.NewReplacer(":topicName", "orders", "subscriptions/:name", "subscriptions/mail", "schedules/:name", "schedules/nightly", "callbacks/:id", "callbacks/evt-0011223344556677-t2", "members/:id", "members/n2", "tasks/:id", "tasks/t1", ":command", "render", ":group", "0")

// routeCases sends a request with every kind of token to every route of the API.
func routeCases() []question {
	tokens := []string{publishClaims, subscribeClaims, `{"sub":"w1","tid":"acme"}`, adminToken}
	for _, scope := range scopes {
		tokens = append(tokens, `{"sub":"w1","tid":"acme","eventTypes":["render"],"scope":"`+scope+`"}`)
	}
	var questions []question
	for _, route := range ops.Routes() {
		for _, token := range tokens {
			questions = append(questions, ask("http.request", route.Method, inPath.Replace(route.Path), token, ""))
		}
	}
	return questions
}
