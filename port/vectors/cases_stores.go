//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	hraft "github.com/hashicorp/raft"
)

func storeCases() []question {
	questions := []question{
		ask("local.marker", 1, 0, "1.0.0", ""), ask("local.marker", 1, 0, "1.0.0", "c1"), ask("local.marker", 8, 7, "1.0.0-rc.1+<a>&b", "c1"), ask("local.marker", 3, 1, "", "6f3c8f0e-0000-4000-8000-000000000001"), ask("local.marker", 0, 0, "x", ""),
		ask("local.recovery", `{}`), ask("local.recovery", `{"lost":[]}`), ask("local.recovery", `{"lost":["<b>","c"]}`),
		ask("local.holds_tasks"),
	}
	for _, was := range []bool{false, true} {
		for _, empty := range []bool{false, true} {
			questions = append(questions, ask("local.joining", was, empty, false), ask("local.joining", was, empty, true))
		}
	}
	const recovery = `{"lost":["b"],"ends":[{"index":1,"term":2},{"index":70000,"term":3}],"at":"2026-10-19T12:00:00.000000001Z"}`
	questions = append(questions, ask("local.recovery", recovery))
	for _, history := range []string{`{}`, `{"began":7}`, `{"began":0,"losses":["b","c","b"],"stayed":["a"],"phase":"recovering"}`, `{"losses":["b"],"phase":"awaiting"}`, `{"losses":[]}`} {
		questions = append(questions, ask("local.history", recovery, history))
	}
	for _, keys := range []string{"local/marker", "raft/log/12345678", "local/marker raft/log/12345678", "local/marker codeq/tasks/t1", "codeq/tasks/t1", "a", "local", "local0", "local/", "raft", "raft0", "raft/", "raft/stable/CurrentTerm zzz", "local/marker raft/x raft0", "m", "local/a m raft/b"} {
		in := []any{}
		for _, key := range strings.Fields(keys) {
			in = append(in, key)
		}
		questions = append(questions, ask("local.holds_tasks", in...))
	}
	for _, term := range []uint64{1, 2, 255, 1 << 40, math.MaxUint64} {
		questions = append(questions, ask("raft.vote", term, "node-2", "node-2.codeq.internal:7000"))
	}
	questions = append(questions, ask("raft.vote", 0, "b", "b:1"), ask("raft.vote", 7, "b", ""), ask("raft.vote", 7, "", "b:1"), ask("raft.vote", 7, "\xff", "[::1]:7000"))
	questions = append(questions, each("raft.read_stable", "", "\x00", eight(0), eight(7), eight(math.MaxUint64), eight(7)+"\x00", eight(7)[1:])...)
	questions = append(questions, each("count.read", "", "0", "1", "42", "+5", "-1", "-0", "007", " 5", "5\n", "1_000", "0x10", "5.0", "9223372036854775807", "9223372036854775808", "٣")...)
	for _, numbers := range [][2]int64{{0, 1}, {0, 0}, {5, 0}, {5, 3}, {999, 1}, {999, 2}, {1000, 0}, {0, 1000}, {0, 1001}, {1500, 1}} {
		questions = append(questions, ask("count.add", numbers[0], numbers[1]))
	}
	return questions
}

// someServers are members as the library has them.
func someServers() []string {
	lists := [][]hraft.Server{
		nil,
		{{ID: "n1", Address: "n1:7000"}},
		{{ID: "n1", Address: "n1.codeq.internal:7000"}, {ID: "n2", Address: "n2.codeq.internal:7000"}, {ID: "n3", Address: "n3.codeq.internal:7000"}},
		{{ID: "n1", Address: "n1:7000"}, {ID: "n4", Address: "n4:7000", Suffrage: hraft.Nonvoter}},
		{{ID: "n1", Address: "n1:7000"}, {ID: "n5", Address: "n5:7000", Suffrage: hraft.Staging}},
		{{ID: hraft.ServerID(repeated(31)), Address: hraft.ServerAddress(repeated(32))}, {ID: hraft.ServerID(repeated(255)), Address: hraft.ServerAddress(repeated(256))}},
		{{ID: "é", Address: ""}},
	}
	for range 20 {
		lists[2] = append(lists[2], hraft.Server{ID: "n", Address: "n:1"})
	}
	texts := make([]string, len(lists))
	for i, list := range lists {
		texts[i] = string(must(json.Marshal(list)))
	}
	return texts
}

func snapshotCases() []question {
	var questions []question
	servers := someServers()
	for _, list := range servers {
		data := answerOf(ask("raft.write_configuration", list))
		questions = append(questions, ask("raft.write_configuration", list), ask("raft.read_configuration", data))
	}
	data := string(answerOf(ask("raft.write_configuration", servers[3])))
	questions = append(questions, each("raft.read_configuration", data[:len(data)-1], data[:5], "", "\x80", "\xc0", "\x81\xa5Other\x01", data+"x")...)
	for i, state := range []string{"", "x", repeated(5000), "\x00\xff"} {
		questions = append(questions, ask("raft.write_snapshot", 7+i, 3, servers[i], 5, state))
	}
	questions = append(questions, ask("raft.write_snapshot", 1, 0, servers[2], 0, "x"), ask("raft.write_snapshot", uint64(math.MaxUint64), uint64(math.MaxUint64), servers[1], uint64(math.MaxUint64), "x"))
	written := answersOf(ask("raft.write_snapshot", 7, 3, servers[3], 5, "state"))
	meta := string(written[1])
	for _, change := range [][2]string{{"", ""}, {`"Size":5`, `"Size":4`}, {`"Size":5`, `"size":5`}, {`"CRC":"`, `"CRC":"AA`}, {`"Version":1`, `"Version":0`}, {`"Version":1`, `"Version":2`}, {`"Version":1`, `"Version":1,"Other":5`}, {"{", ""}, {"3-7-1792411200000", "3-7-1"}, {`"Index":7`, `"Index":8`}} {
		questions = append(questions, ask("raft.read_snapshot", strings.Replace(meta, change[0], change[1], 1), "state"))
	}
	return append(questions, ask("raft.read_snapshot", meta, "State"), ask("raft.read_snapshot", meta, "stat"), ask("raft.read_snapshot", meta, ""), ask("raft.read_snapshot", "", "state"), ask("raft.read_snapshot", meta+"x", "state"))
}

// raftMessageCases are every message between members.
func raftMessageCases() []question {
	var questions []question
	requests := someRequests()
	for _, request := range requests {
		question := ask("raft.request", request[0], request[1], request[2])
		questions = append(questions, question, ask("raft.read_request", answerOf(question)))
	}
	vote := string(answerOf(ask("raft.request", requests[0][0], requests[0][1], "")))
	questions = append(questions, each("raft.read_request", "", "\x05", "\x63", vote[:1], vote[:len(vote)-1], vote[:len(vote)/2], vote+vote, vote+"\x09", "\x01\x80", "\x04\x80", "\x04\xc0", "\x01\x81\xa4Term\xcd\x01\x02", "\x01\x81\xa5Other\x01", "\x01\x81\xa4Term\xa1x", "\x01\x81\xa4Term\xff")...)
	failures := []string{"", "no leader", repeated(40)}
	answers := someAnswers()
	for _, kind := range slices.Sorted(maps.Keys(answers)) {
		for i, message := range answers[kind] {
			question := ask("raft.answer", kind, failures[i%len(failures)], message)
			questions = append(questions, question, ask("raft.read_answer", kind, answerOf(question)))
		}
	}
	granted := string(answerOf(ask("raft.answer", "request_vote", "", `{"Term":7,"Granted":true}`)))
	questions = append(questions, ask("raft.read_answer", "request_vote", ""), ask("raft.read_answer", "request_vote", granted[:1]), ask("raft.read_answer", "request_vote", granted[:len(granted)-1]), ask("raft.read_answer", "request_vote", granted+"x"), ask("raft.read_answer", "append_entries", granted), ask("raft.read_answer", "request_vote", "\xc0\xc0"), ask("raft.read_answer", "request_vote", "\x01\x80"))
	return append(questions, each("raft.connection", 0, 1, 255, 256, uint32(math.MaxUint32))...)
}

// someRequests are kinds, messages, and states.
func someRequests() [][3]string {
	code := func(text string) string { return base64.StdEncoding.EncodeToString([]byte(text)) }
	from := fmt.Sprintf(`"ProtocolVersion":3,"ID":%q,"Addr":%q`, code("n1"), code("n1.codeq.internal:7000"))
	entry := func(index, kind int, data string, at time.Time) string {
		return fmt.Sprintf(`{"Index":%d,"Term":3,"Type":%d,"Data":%q,"Extensions":null,"AppendedAt":%q}`, index, kind, code(data), at.Format(time.RFC3339Nano))
	}
	members := string(answerOf(ask("raft.write_configuration", someServers()[3])))
	all := [][3]string{
		{"request_vote", `{` + from + `,"Term":7,"LastLogIndex":300,"LastLogTerm":6}`},
		{"request_vote", `{` + from + `,"Term":18446744073709551615,"LastLogIndex":70000,"LastLogTerm":4294967296,"LeadershipTransfer":true}`},
		{"request_vote", `{}`},
		{"request_vote", `{` + from + `,"Term":7,"Candidate":"AAE="}`},
		{"request_pre_vote", `{` + from + `,"Term":7,"LastLogIndex":128,"LastLogTerm":127}`},
		{"request_pre_vote", `{}`},
		{"timeout_now", `{` + from + `}`},
		{"timeout_now", `{}`},
		{"append_entries", `{` + from + `,"Term":7}`},
		{"append_entries", `{}`},
		{"append_entries", `{` + from + `,"Term":7,"Entries":[]}`},
		{"append_entries", `{` + from + `,"Term":7,"PrevLogEntry":300,"PrevLogTerm":6,"LeaderCommitIndex":299}`},
		{"append_entries", `{` + from + `,"Term":7,"PrevLogEntry":300,"PrevLogTerm":6,"LeaderCommitIndex":299,"Entries":[` + strings.Join([]string{entry(301, 0, "\x00\xff", noon), entry(302, 1, "", time.Time{}), entry(303, 5, members, noon.In(time.FixedZone("", -3*3600))), entry(304, 4, "x", time.Unix(0, 1).UTC())}, ",") + `]}`},
		{"append_entries", `{"Entries":[{"Index":1,"Data":"eA==","Extensions":"AQI="}]}`},
		{"install_snapshot", `{` + from + `,"SnapshotVersion":1,"Term":7,"Leader":"AAE=","LastLogIndex":300,"LastLogTerm":6,"Peers":"kA==","Configuration":` + fmt.Sprintf("%q", code(members)) + `,"ConfigurationIndex":5,"Size":5}`, "state"},
		{"install_snapshot", `{"Size":0}`},
		{"install_snapshot", `{"Term":7,"Size":9}`, "state"},
		{"install_snapshot", `{"Term":7,"Size":5000}`, repeated(5000)},
	}
	entries := make([]string, 20)
	for i := range entries {
		entries[i] = entry(i+1, 0, repeated(i*17), noon)
	}
	return append(all, [3]string{"append_entries", `{` + from + `,"Term":7,"Entries":[` + strings.Join(entries, ",") + `]}`})
}

// someAnswers are the messages of answers by their kind.
func someAnswers() map[string][]string {
	const from = `"ProtocolVersion":3,"ID":"bjE=","Addr":"bjE6NzAwMA=="`
	return map[string][]string{
		"append_entries":   {`{` + from + `,"Term":7,"LastLog":300,"Success":true}`, `{` + from + `,"Term":8,"LastLog":299,"NoRetryBackoff":true}`, `{}`},
		"request_vote":     {`{` + from + `,"Term":7,"Granted":true}`, `{` + from + `,"Term":8,"Peers":"kA=="}`, `{}`},
		"request_pre_vote": {`{` + from + `,"Term":7,"Granted":true}`, `{}`},
		"install_snapshot": {`{` + from + `,"Term":7,"Success":true}`, `{}`},
		"timeout_now":      {`{` + from + `}`, `{}`},
	}
}
