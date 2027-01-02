//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"math"
	"time"
)

// bucketCall is what ops.rate.bucket reads.
type bucketCall struct {
	What  string  `json:"what"`
	After int64   `json:"after"`
	Rate  float64 `json:"rate,omitempty"`
	Burst float64 `json:"burst,omitempty"`
}

func rateCases() []question {
	d := seeded(24)
	takes := func(after ...time.Duration) []bucketCall {
		var calls []bucketCall
		for _, t := range after {
			calls = append(calls, bucketCall{What: "wait", After: int64(t)}, bucketCall{What: "take", After: int64(t)}, bucketCall{What: "full", After: int64(t)})
		}
		return calls
	}
	var questions []question
	for _, bucket := range [][2]float64{{1, 1}, {0.5, 1}, {3, 3}, {10, 2}, {0.001, 1}, {100000, 100000}, {1.0 / 3, 1.5}, {1, 0}, {1e300, 1e300}} {
		questions = append(questions, ask("rate.bucket", bucket[0], bucket[1], takes(0, 0, 0, time.Nanosecond, time.Millisecond, time.Second/3, time.Second, time.Second, time.Minute, 24*time.Hour, 24*time.Hour-time.Second)),
			ask("rate.bucket", bucket[0], bucket[1], []bucketCall{{What: "return"}, {What: "full"}, {What: "take"}, {What: "return", After: 5}, {What: "full", After: 5}, {What: "take", After: 5}, {What: "configure", After: 10, Rate: 2, Burst: 5}, {What: "take", After: 10}, {What: "wait", After: 10}, {What: "configure", After: int64(time.Second), Rate: 2, Burst: 1}, {What: "take", After: int64(time.Second)}, {What: "take", After: int64(time.Second)}, {What: "wait", After: int64(time.Second)}}))
	}
	return append(questions, some(100, func() question {
		var after int64
		calls := some(5+d.IntN(25), func() bucketCall {
			if d.IntN(12) > 0 {
				after += d.Int64N(int64(time.Second) >> d.IntN(20))
			} else {
				after -= d.Int64N(int64(time.Second)) // a clock that is set back
			}
			call := bucketCall{What: pick(d, "take", "take", "take", "wait", "wait", "full", "return", "configure"), After: after}
			if call.What == "configure" {
				call.Rate, call.Burst = math.Round(d.Float64()*1e6)/1e4, float64(1+d.IntN(20))
			}
			return call
		})
		return ask("rate.bucket", math.Round(d.Float64()*1e6)/1e4, float64(1+d.IntN(20)), calls)
	})...)
}

// forwardCases begin with the seeds of FuzzForwardTarget and FuzzClaimWaitSeconds. The
// server does not send a request to a host that only a hint names.
func forwardCases() []question {
	const self, uri = "http://codeq-0:8080", "/v1/codeq/tasks?x=1"
	questions := fuzzSeeds()["FuzzForwardTarget"]
	for _, peer := range [][2]string{
		{"http://codeq-1.queue.svc.cluster.local:8080", "http://codeq-1.queue.svc.cluster.local:8080"},
		{"http://codeq-1:8080", "http://codeq-1:8080/"},
		{"http://codeq-1:8080", "http://attacker.example"},
		{"http://user:pw@codeq-1:8080", "http://user:pw@codeq-1:8080"},
		{"https://codeq-2:8443/prefix", "https://codeq-2:8443/prefix"},
		{"", ""},
		{"http://codeq-1:8080/", "http://codeq-1:8080"},
		{"http://codeq-1:8080", "HTTP://CODEQ-1:8080"},
		{"http://codeq-1:8080", self},
		{"http://codeq-1:8080", self + "/"},
		{"http://codeq-1:8080", "https://codeq-1:8080"},
		{"http://codeq-1", "http://codeq-1:80"},
		{"http://codeq-1:8080", "http://codeq-1:8080?x"},
		{"http://codeq-1:8080", "http://codeq-1:8080#x"},
		{"http://codeq-1:8080", "codeq-1:8080"},
		{"codeq-1:8080", "codeq-1:8080"},
		{"http://codeq-1:8080/p/", "http://codeq-1:8080/p"},
		{"http://codeq-1:8080?q", "http://codeq-1:8080?q"},
		{"ftp://codeq-1", "ftp://codeq-1"},
	} {
		for _, target := range []string{uri, "/", "/v1/codeq/tasks/a%2Fb", "/v1//codeq/../x", "/v1/codeq/tasks/%41?%zz", "/é?é=%20+&;"} {
			questions = append(questions, ask("forward.target", self, peer[0], peer[1], target))
		}
	}
	questions = append(questions, each("forward.peer", append(webhooks(), "http://codeq-1:8080", "http://codeq-1:8080/", "http://codeq-1:8080/a/b", "http://codeq-1:8080?x", "http://codeq-1:8080?", "http://codeq-1:8080#x", "http://user@codeq-1")...)...)
	questions = append(questions, each("forward.claim_wait", `{"waitSeconds":10}`, `{"waitSeconds":-1}`, `{"waitSeconds":1e9}`, `[]`, ``, `{}`, `null`, `{"waitSeconds":null}`, `{"waitSeconds":"10"}`, `{"waitSeconds":1.5}`, `{"waitSeconds":30}`, `{"waitSeconds":31}`, `{"waitSeconds":9223372036854775807}`, `{"waitSeconds":9223372036854775808}`, `{"WAITSECONDS":7}`, `{"waitSeconds":7}x`, `{"waitSeconds":7`, `{"waitSeconds":1,"waitSeconds":2}`, `{"waitſeconds":8}`)...)
	for _, body := range []string{``, `{}`, ` { } `, `null`, `[]`, `{"a":1}`, "{\"z\":1.0,\n \"a\":\"<b>\"}", `{"leader":"x"}`, `{"a":1}x`, `{`, `"x"`, `{"a":1,"a":2}`, `{"a":1e400}`} {
		questions = append(questions, ask("forward.with_field", body, "leader", "http://codeq-1:8080?a&b"), ask("forward.with_field", body, "", ""))
	}
	return questions
}
