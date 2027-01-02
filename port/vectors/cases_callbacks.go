//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func callbackCases() []question {
	reasons := append([]string{"", "UNDELIVERED", "MAX_ATTEMPTS_LEASE_EXPIRED", "failed_result", "max_attempts", "x"}, failureReasons...)
	tasks := someTasks()
	results := []string{"", `{}`, aLargeNumber, `{"taskId":"t1","status":"COMPLETED","result":{"z":"<b>&","a":[1e21,0.1,"\u2028"]},"completedAt":"2026-10-19T12:00:00Z","artifacts":[{"name":"log","url":"https://x/?a&b"}],"workerId":"w1"}`, `{"status":"FAILED","error":"late\n<x>"}`}
	var questions []question
	for _, status := range someStatuses {
		for _, reason := range reasons {
			questions = append(questions, ask("callback.type", status, reason))
		}
	}
	for _, kind := range kindsOfTasks {
		task := tasks[kind]
		questions = append(questions, ask("callback.id", task))
		for _, result := range results {
			questions = append(questions, ask("callback.event", "evt-0011223344556677-t1", task, failureReasons[0], result, noon))
		}
		questions = append(questions, ask("callback.event", "evt-x", task, "", "", noon.In(time.FixedZone("", -3*3600))))
	}
	questions = append(questions, each("callback.task_of", "", "evt-", "evt-0011223344556677", "evt-0011223344556677-", "evt-0011223344556677-t1", "evt-0011223344556677-orders:m1", "evt-001122334455667g-t1", "EVT-0011223344556677-t1", "evt-AABBCCDDEEFF0011-t1", "evt-0011223344556677_t1", "evt-0011223344556677-a b", "evt-0011223344556677-"+repeated(256), "evt-0011223344556677-"+repeated(257), "0011223344556677-t1")...)
	return concat(questions, each("callback.state", "", "pending", "failed", "Pending", "delivered", " failed"), deliveryCases(tasks["full"]), signatureCases())
}

// failureReasons are why a task can end in the queue of the dead letters.
var failureReasons = []string{"FAILED_RESULT", "NOT_RETRYABLE", "MAX_ATTEMPTS", "LEASE_EXPIRED", "MAX_DEFERRALS"}

func deliveryCases(task domain.Task) []question {
	first := callback.NewDelivery(callback.NewEvent("evt-0011223344556677-t1", &task, "", nil, noon), &task, noon)
	tried, bare := first, first
	tried.Attempts, tried.RoundAttempts, tried.LastError, tried.LastAttemptAt, tried.ContentUntil = 9, 4, "500 <no>", noon.Add(time.Minute), noon.Add(time.Hour)
	bare.TraceParent, bare.TraceState = "", ""
	var questions []question
	for _, delivery := range []callback.Delivery{first, tried, bare} {
		for _, parent := range []string{"", "00-0af7651916cd43dd8448eb211c80319c-00f067aa0ba902b7-01", "00-0AF7651916CD43DD8448EB211C80319C-00f067aa0ba902b7-01", "00-ffffffffffffffffffffffffffffffff-00f067aa0ba902b7-00", "00-0af7651916cd43dd8448eb211c80319c-01", " 00-0af7651916cd43dd8448eb211c80319c-00f067aa0ba902b7-01 ", "x"} {
			questions = append(questions, ask("callback.sent_in", delivery, parent, "a=b"))
		}
		questions = append(questions, ask("callback.again", delivery, noon.Add(time.Hour).In(time.FixedZone("", 3600))))
	}
	return append(questions, append(failedDeliveries(first), failedDeliveries(tried)...)...)
}

func failedDeliveries(delivery callback.Delivery) []question {
	var questions []question
	for _, most := range []int{0, delivery.RoundAttempts + 1, delivery.RoundAttempts + 2} {
		for _, final := range []bool{false, true} {
			for _, later := range []time.Duration{time.Hour, 24*time.Hour - time.Minute, 24*time.Hour + time.Nanosecond} {
				questions = append(questions, ask("callback.after", delivery, most, int64(24*time.Hour), "status 500 <x>", final, noon.Add(later), int64(time.Minute)))
			}
		}
	}
	return questions
}

func signatureCases() []question {
	var questions []question
	for _, secret := range []string{"", "s", "secret", "é", repeated(64), repeated(65)} {
		for _, body := range []string{"", "{}", `{"a":"\u003c"}`, "\xff\x00"} {
			questions = append(questions, ask("hash.signature", secret, noon, body))
		}
	}
	return questions
}

func webhookCases() []question {
	questions := each("webhook.check", webhooks()...)
	hosts := []string{"hooks.example", "HOOKS.example", "a.hooks.example", "hooks.example.evil", "xhooks.example", "hooks.example.", "127.0.0.1", "10.1.2.3", "[::1]", "[::ffff:10.0.0.1]", "é.example", "xn--9ca.example", "localhost"}
	lists := []struct {
		schemes, hosts []string
		private        bool
	}{
		{nil, nil, false},
		{nil, nil, true},
		{[]string{"https"}, nil, false},
		{[]string{"HTTPS", " http "}, nil, false},
		{[]string{"ftp"}, nil, false},
		{[]string{""}, nil, false},
		{nil, []string{"hooks.example"}, false},
		{nil, []string{"*.hooks.example"}, false},
		{nil, []string{".hooks.example"}, false},
		{nil, []string{"*"}, false},
		{nil, []string{"10.0.0.0/8"}, false},
		{nil, []string{"10.0.0.1/33"}, false},
		{nil, []string{"10.1.2.3"}, true},
		{nil, []string{"::1"}, false},
		{nil, []string{"::ffff:0:0/96"}, false},
		{nil, []string{"hooks.example:443"}, false},
		{nil, []string{"a b"}, false},
		{nil, []string{""}, false},
		{nil, []string{"*.*.example"}, false},
		{nil, []string{"é.example"}, false},
		{[]string{"https"}, []string{"Hooks.Example.", "127.0.0.1"}, true},
	}
	for _, list := range lists {
		for _, host := range hosts {
			questions = append(questions, ask("webhook.policy", list.schemes, list.hosts, list.private, "https://"+host+"/x"))
		}
		questions = append(questions, ask("webhook.policy", list.schemes, list.hosts, list.private, "http://hooks.example:8080/x"), ask("webhook.policy", list.schemes, list.hosts, list.private, "x"))
	}
	for _, url := range webhooks() {
		questions = append(questions, ask("webhook.policy", []string{"https"}, []string{"hooks.example", "*.example"}, true, url), ask("webhook.policy", []string(nil), []string(nil), true, url))
	}
	return append(questions, dialCases()...)
}

// dialCases are about the address that a name has been resolved to.
func dialCases() []question {
	var questions []question
	for _, address := range []string{
		"93.184.216.34", "0.0.0.0", "10.0.0.1", "10.255.255.255", "11.0.0.0", "100.64.0.1", "100.63.255.255", "100.127.255.255", "100.128.0.0", "127.0.0.1", "127.255.255.255", "169.254.169.254", "172.15.255.255", "172.16.0.1", "172.31.255.255", "172.32.0.0", "192.0.0.1", "192.0.2.1", "192.88.99.1", "192.168.0.1", "198.17.255.255", "198.18.0.1", "198.19.255.255", "198.20.0.0", "198.51.100.1", "203.0.113.1", "224.0.0.1", "239.255.255.255", "240.0.0.1", "255.255.255.255",
		"[::]", "[::1]", "[::2]", "[::ffff:10.0.0.1]", "[::ffff:93.184.216.34]", "[::10.0.0.1]", "[64:ff9b::a00:1]", "[64:ff9b:1::1]", "[100::1]", "[2001::1]", "[2001:db8::1]", "[2002:a00:1::]", "[2606:2800:220:1::1]", "[fc00::1]", "[fdff::1]", "[fe80::1]", "[fe80::1%en0]", "[febf::1]", "[fec0::1]", "[ff02::1]", "hooks.example", "",
	} {
		questions = append(questions, ask("webhook.dial", []string(nil), []string(nil), true, address+":443"), ask("webhook.dial", []string(nil), []string{"10.0.0.0/8", "fe80::/10"}, true, address+":443"))
	}
	return append(questions, ask("webhook.dial", []string(nil), []string(nil), false, "10.0.0.1:443"), ask("webhook.dial", []string(nil), []string{"93.184.216.34"}, false, "10.0.0.1:443"), ask("webhook.dial", []string(nil), []string(nil), true, "10.0.0.1"), ask("webhook.dial", []string(nil), []string(nil), true, "x"))
}
