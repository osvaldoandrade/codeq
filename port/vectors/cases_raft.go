//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/port/oracle/ops"
)

// answerOf is the first result of a question, for a case that goes on from it.
func answerOf(q question) []byte { return answersOf(q)[0] }

func answersOf(q question) [][]byte {
	answer := must(ops.Ask(q.op, q.in))
	if answer.Refusal != nil || answer.Panic != "" {
		panic(q.op + ": " + answer.Panic)
	}
	return answer.Fields
}

// damaged are a record with one thing wrong in it.
func damaged(record []byte) [][]byte {
	out := [][]byte{nil, record[:len(record)/2], record[:len(record)-1], append(append([]byte{}, record...), 0)}
	for _, at := range []int{0, 1, len(record) / 2, len(record) - 1} {
		changed := append([]byte{}, record...)
		changed[at] ^= 0x41
		out = append(out, changed)
	}
	return out
}

type change struct {
	What  string `json:"what"`
	Key   []byte `json:"key"`
	Value []byte `json:"value,omitempty"`
}

func raftCases() []question {
	numbers := []uint64{0, 1, 2, 127, 128, 255, 256, 65535, 65536, math.MaxUint32, math.MaxUint32 + 1, 1<<53 + 1, math.MaxInt64, math.MaxInt64 + 1, math.MaxUint64}
	var questions []question
	for i, n := range numbers {
		questions = append(questions, ask("raft.write_log", n, numbers[(i+5)%len(numbers)], i%6, "", "", noon), ask("raft.log_key", n), ask("raft.read_log_key", answerOf(ask("raft.log_key", n))),
			ask("raft.write_applied", n, numbers[(i+1)%len(numbers)], numbers[(i+2)%len(numbers)], numbers[(i+3)%len(numbers)]), ask("raft.write_applied", n, 1, 2, 0))
	}
	for _, size := range []int{1, 15, 16, 31, 32, 255, 256} {
		questions = append(questions, ask("raft.write_log", 7, 2, 0, repeated(size), repeated(size/2), noon))
	}
	for _, at := range []time.Time{{}, time.Unix(0, 0).UTC(), time.Unix(1792411200, 0).UTC(), time.Unix(-1, 0).UTC(), time.Unix(1<<32, 5).UTC(), time.Unix(1<<34, 5).UTC(), noon.In(time.FixedZone("", -3*3600))} {
		questions = append(questions, ask("raft.write_log", 7, 2, 0, "\x00\xff", "", at))
	}
	log := answerOf(ask("raft.write_log", 7, 2, 1, "data", "more", noon))
	first, second := answerOf(ask("raft.write_applied", 7, 2, 3, 0)), answerOf(ask("raft.write_applied", 7, 2, 3, 9))
	questions = append(questions, ask("raft.read_log", log), ask("raft.read_applied", first), ask("raft.read_applied", second), ask("raft.read_applied", answerOf(ask("raft.write_applied", 0, 2, 3, 0))))
	questions = append(questions, each("raft.read_applied", append(damaged(first), damaged(second)...)...)...)
	questions = append(questions, each("raft.read_log", log[:0], log[:len(log)/2], []byte("\x80"), []byte("\x81\xa5Index\x07"), []byte("\x81\xa5Other\x07"), []byte("\xc0"), []byte("\x81\xa4Data\xc4\x01a"), []byte("\x81\xa4Data\xd9\x01a"))...)
	questions = append(questions, each("raft.read_log_key", "", "raft/log/", "raft/log/1234567", "raft/log/12345678", "raft/log/123456789", "raft/stable/CurrentTerm")...)
	questions = append(questions, each("raft.stable_key", "", "CurrentTerm", "LastVoteTerm", "LastVoteCand", "\xff")...)
	questions = append(questions, each("raft.greeting", 0, 1, 2, 3, 256, math.MaxUint32)...)
	return concat(questions, batchCases(), snapshotCases(), raftMessageCases())
}

func batchCases() []question {
	batches := [][]change{
		{},
		{{"set", []byte("a"), []byte("b")}},
		{{"set", nil, nil}},
		{{"delete", []byte("a"), nil}},
		{{"delete_range", []byte("a"), []byte("b")}},
		{{"set", []byte("a"), []byte("1")}, {"set", []byte("a"), []byte("2")}, {"delete", []byte("a"), nil}, {"delete_range", []byte("a\x00"), []byte("z\xff")}, {"set", []byte(repeated(127)), []byte(repeated(128))}, {"set", []byte("long"), []byte(repeated(300))}},
	}
	var questions []question
	for i, batch := range batches {
		data := answerOf(ask("raft.write_batch", batch))
		questions = append(questions, ask("raft.write_batch", batch), ask("raft.read_batch", data))
		if i > 0 && i < 5 {
			questions = append(questions, each("raft.read_batch", damaged(data)...)...)
		}
	}
	return append(questions, ask("raft.read_batch", strings.Repeat("\x00", 12)), ask("raft.read_batch", strings.Repeat("\x00", 11)))
}

func archiveCases() []question {
	type pair [2][]byte
	some := []pair{{[]byte("codeq/a"), []byte("1")}, {[]byte("codeq/a\x00"), nil}, {[]byte("codeq/b"), []byte(repeated(300))}, {[]byte("codeq/\xff"), []byte("\xff")}}
	lists := [][]pair{{}, some, {{nil, []byte("x")}}, {{[]byte("raft/log/1"), nil}}, {{[]byte("codeq/"), nil}}, {some[1], some[0]}, {some[0], some[0]}}
	questions := []question{}
	for _, list := range lists {
		questions = append(questions, ask("stream.write", list))
	}
	stream := answerOf(ask("stream.write", some))
	questions = append(questions, each("stream.read", append(damaged(stream), stream, answerOf(ask("stream.write", lists[0])), []byte("CDQS\x00\x00\x00\x02"), []byte("CDQS"), []byte("XXXX\x00\x00\x00\x01"))...)...)
	manifest := func(shards int) json.RawMessage {
		list := []map[string]any{}
		for i := range shards {
			list = append(list, map[string]any{"index": 9, "capturedAt": noon, "appliedIndex": 7 + i, "term": 2})
		}
		return must(json.Marshal(map[string]any{"createdBy": map[string]string{"version": "v1.2.3", "commit": "abc<1>"}, "clusterId": "c1", "dataFormatVersion": 3, "numShards": shards, "shards": list}))
	}
	// The state of the first shard begins with the cluster record.
	first := append([]pair{{[]byte("codeq/_cluster"), []byte(`{"clusterId":"c1"}`)}}, some[:2]...)
	questions = append(questions, ask("archive.write", manifest(1), [][]pair{first}), ask("archive.write", manifest(0), [][]pair{}), ask("archive.write", `{"shards":[{}]}`, [][]pair{{}}))
	file := answerOf(ask("archive.write", manifest(2), [][]pair{first, some}))
	questions = append(questions, ask("archive.write", manifest(2), [][]pair{first, some}), ask("archive.read", file), ask("archive.read", ""), ask("archive.read", "x"),
		ask("archive.read", answerOf(ask("archive.write", manifest(1), [][]pair{some}))), ask("archive.read", answerOf(ask("archive.write", `{"clusterId":"c2","shards":[{}]}`, [][]pair{first}))))
	// The header of a file in the archive is a block of 512 bytes, and so is its content.
	for _, cut := range []int{512, 1024, 2048, len(file) - 1} {
		questions = append(questions, ask("archive.read", file[:cut]))
	}
	digest := bytes.Index(file, []byte("sha256")) + len(`sha256":`) + 4
	for _, at := range []int{0, 512, 3*512 + 70, 5 * 512, digest} {
		changed := bytes.Clone(file)
		changed[at] ^= 1
		questions = append(questions, ask("archive.read", changed))
	}
	return append(questions, ask("archive.read", append(bytes.Clone(file), 0)))
}
