package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/osvaldoandrade/codeq/port/oracle/ops"
)

// subjects are the files, in the order of their names.
var subjects = []subject{
	{"access", "Whom the routes let in: how the header of a token is read, what the validators can say about it, and what each scope opens.", accessCases},
	{"archives", "The framing of a stream with the state of a store, and the file of a backup.", archiveCases},
	{"audit", "What an administrative action leaves in the trail, and how records are selected.", auditCases},
	{"backoff", "The seconds before the next attempt of a task, with the number that is drawn given.", backoffCases},
	{"callbacks", "The events of ended tasks, their IDs, bodies and deliveries, and when a delivery is tried again.", callbackCases},
	{"canonical-json", "The JSON of payloads, results and progress reports, and how strings and numbers are written.", jsonCases},
	{"cluster", "The members of a cluster: their records, what may be changed, and what a node does when it starts or has lost the others.", memberCases},
	{"configuration", "What the file and the environment make of the settings, and everything that is wrong with them.", configCases},
	{"cron", "The slots of rules in time zones, also when the clocks change, and the rules that are refused.", cronCases},
	{"cursors", "The cursors of listings, and how a page goes on from one.", cursorCases},
	{"dead-letters", "Where a dead task comes from and goes to, and the identity of a task with a deadline.", deadLetterCases},
	{"errors", "The status, the headers and the body of an answer for every error code.", errorCases},
	{"forwarding", "Which node a request is sent on to, and its address.", forwardCases},
	{"hashes", "The shard of a key, the ID of a topic and of a schedule, and the signature of a callback.", hashCases},
	{"idempotency-keys", "The stored forms of an idempotency key, and the keys of the slots of a schedule.", idempotencyCases},
	{"memory", "The memory limit of a container and what the server makes of it.", memoryCases},
	{"messages", "The tasks that a message becomes, and when a stored one is a copy of it.", messageCases},
	{"metrics", "The names, types, labels and buckets of all metrics, and the text in which they are scraped.", metricCases},
	{"names", "Which names are valid, and how a message quotes a text.", nameCases},
	{"queue-keys", "The keys of the queue index, their ranges, how they are read, and the note of an entry.", queueKeyCases},
	{"raft", "The records of the Raft log, their keys, the applied record, the greeting, and the batch in an entry.", raftCases},
	{"rates", "What a token bucket answers in a series of calls.", rateCases},
	{"record-keys", "The keys of every other record.", recordKeyCases},
	{"records", "The JSON of every stored and answered record, and the trace context of a task.", recordCases},
	{"requests", "How a request is read, what the services and the storage are asked for, and the answer.", requestCases},
	{"rules", "The rules about metadata, states, results and sizes, and the limits of an operator.", ruleCases},
	{"schedules", "How a schedule is made, what it does when it is late, and how it is read from storage.", scheduleCases},
	{"stores", "What a node writes into a store besides the state of the queues: its marker, its part in the cluster, its vote, and the count of the tasks with a deadline.", storeCases},
	{"streams", "What a producer and a worker can say over gRPC, what the server makes of it, and how it answers.", streamCases},
	{"tasks", "What happens to the record of a task: attempts, cancels, results and replays.", taskCases},
	{"times", "How times are read, written and rounded.", timeCases},
	{"tokens", "What the claims of a token give: a tenant, a role, scopes, a grant or a binding.", tokenCases},
	{"topics", "The policies of topics and subscriptions, and how they are read from storage.", topicCases},
	{"webhooks", "Which URL and which address an operator lets a callback go to.", webhookCases},
}

// subject is what one file is about.
type subject struct {
	name, about string
	questions   func() []question
}

// question is a question to an operation of port/oracle/ops.
type question struct {
	op string
	in [][]byte
}

// ask makes a question. Every input becomes a field as in ops.Args: a time in RFC
// 3339, and what has parts as JSON.
func ask(op string, in ...any) question {
	q := question{op: op, in: make([][]byte, len(in))}
	for i, value := range in {
		q.in[i] = input(value)
	}
	return q
}

// each asks an operation with one field about every input.
func each[T any](op string, inputs ...T) []question {
	questions := make([]question, len(inputs))
	for i, in := range inputs {
		questions[i] = ask(op, in)
	}
	return questions
}

func input(value any) []byte {
	switch v := value.(type) {
	case []byte:
		return v
	case string:
		return []byte(v)
	case time.Time:
		return v.AppendFormat(nil, time.RFC3339Nano)
	case float64:
		return strconv.AppendFloat(nil, v, 'g', -1, 64)
	case bool, int, int64, uint64, int32, uint32:
		return fmt.Append(nil, v)
	default:
		text, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		return text
	}
}

// file is the head of a file. Its cases follow, one in a line.
type file struct {
	Subject    string               `json:"subject"`
	About      string               `json:"about"`
	Operations map[string]operation `json:"operations"`
}

type operation struct {
	In   []string `json:"in"`
	Out  []string `json:"out"`
	From string   `json:"from"`
}

// vector is one case. Refusal has the code, the message and the field of a
// refusal, the last one only when there is one.
type vector struct {
	Op      string  `json:"op"`
	In      []value `json:"in"`
	Out     []value `json:"out,omitzero"`
	Refusal []value `json:"refusal,omitempty"`
	Panic   string  `json:"panic,omitempty"`
}

// value is a string of bytes: a JSON string, or {"hex": "…"} when the bytes are no
// UTF-8, or when that is shorter.
type value []byte

// MarshalJSON writes the bytes.
func (v value) MarshalJSON() ([]byte, error) {
	coded := fmt.Appendf(nil, `{"hex":"%x"}`, []byte(v))
	if !utf8.Valid(v) {
		return coded, nil
	}
	if text, err := readable(string(v)); err != nil || len(text) <= len(coded) {
		return text, err
	}
	return coded, nil
}

// readable is JSON without the escapes for HTML.
func readable(v any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(v)
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), err
}

// render asks the questions of the subject and returns its file.
func (s subject) render() (content []byte, cases int, err error) {
	questions := s.questions()
	head, err := s.head(questions)
	if err != nil {
		return nil, 0, err
	}
	out := bytes.NewBuffer(bytes.TrimSuffix(head, []byte("\n}")))
	out.WriteString(",\n  \"cases\": [")
	seen := map[string]bool{}
	for _, q := range questions {
		line, err := q.answered()
		if err != nil {
			return nil, 0, err
		}
		if seen[string(line)] {
			continue
		}
		if cases++; cases > 1 {
			out.WriteString(",")
		}
		seen[string(line)] = true
		out.WriteString("\n    ")
		out.Write(line)
	}
	out.WriteString("\n  ]\n}\n")
	return out.Bytes(), cases, nil
}

func (s subject) head(questions []question) ([]byte, error) {
	f := file{Subject: s.name, About: s.about, Operations: map[string]operation{}}
	for _, q := range questions {
		op, found := ops.Find(q.op)
		if !found {
			return nil, fmt.Errorf("there is no operation %q", q.op)
		}
		f.Operations[q.op] = operation{In: strings.Fields(op.In), Out: strings.Fields(op.Out), From: op.From}
	}
	text, err := readable(f)
	if err != nil {
		return nil, err
	}
	var indented bytes.Buffer
	err = json.Indent(&indented, text, "", "  ")
	return indented.Bytes(), err
}

// answered asks the question and returns the line of the file.
func (q question) answered() ([]byte, error) {
	answer, err := ops.Ask(q.op, slices.Clone(q.in))
	if err != nil {
		return nil, err
	}
	v := vector{Op: q.op, In: values(q.in), Panic: answer.Panic}
	switch {
	case answer.Panic != "":
	case answer.Refusal != nil:
		refusal := [][]byte{[]byte(answer.Refusal.Code), []byte(answer.Refusal.Message)}
		if answer.Refusal.Field != "" {
			refusal = append(refusal, []byte(answer.Refusal.Field))
		}
		v.Refusal = values(refusal)
	default:
		v.Out = values(answer.Fields)
	}
	return readable(v)
}

func values(fields [][]byte) []value {
	out := make([]value, len(fields))
	for i, field := range fields {
		out[i] = field
	}
	return out
}

func concat(groups ...[]question) []question { return slices.Concat(groups...) }

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}
