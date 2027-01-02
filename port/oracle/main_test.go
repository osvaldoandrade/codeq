package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/port/oracle/ops"
)

func TestMain(m *testing.M) {
	ops.Quiet()
	os.Exit(m.Run())
}

func question(fields ...string) []byte {
	rest := binary.BigEndian.AppendUint32(nil, uint32(len(fields)))
	for _, field := range fields {
		rest = append(binary.BigEndian.AppendUint32(rest, uint32(len(field))), field...)
	}
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(rest))), rest...)
}

// answer is a frame of the other direction, read by the description of the package.
type answer struct {
	kind   byte
	fields []string
}

func answers(t *testing.T, stream []byte) (all []answer) {
	t.Helper()
	next := func(n uint32) []byte {
		if uint64(n) > uint64(len(stream)) {
			t.Fatalf("the answers end early: %d of %d bytes", len(stream), n)
		}
		part := stream[:n]
		stream = stream[n:]
		return part
	}
	for len(stream) > 0 {
		length := binary.BigEndian.Uint32(next(4))
		end := len(stream) - int(length)
		a := answer{kind: next(1)[0]}
		for range binary.BigEndian.Uint32(next(4)) {
			a.fields = append(a.fields, string(next(binary.BigEndian.Uint32(next(4)))))
		}
		if len(stream) != end {
			t.Fatalf("a frame of %d bytes ends %d before its end", length, len(stream)-end)
		}
		all = append(all, a)
	}
	return all
}

func TestEachQuestionHasItsAnswer(t *testing.T) {
	in := slices.Concat(
		question("json.payload", "{\"b\" : 1.0, \"a\": \"\xff\"}"),
		question("json.payload", "{"),
		question("callback.read_due", "x"),
		question("no.such"),
		question("json.payload"),
		question("time.truncate", "no time"),
		question("json.text", ""),
	)
	var out bytes.Buffer
	if err := serve(bytes.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	got := answers(t, out.Bytes())
	kinds := make([]byte, len(got))
	for i, a := range got {
		kinds[i] = a.kind
	}
	if want := []byte{kindResults, kindRefusal, kindNonsense, kindNonsense, kindNonsense, kindNonsense, kindResults}; !bytes.Equal(kinds, want) {
		t.Fatalf("the kinds are %v, want %v: %q", kinds, want, got)
	}
	if want := `{"a":"` + "\ufffd" + `","b":1.0}`; got[0].fields[0] != want {
		t.Errorf("the payload is %s, want %s", got[0].fields[0], want)
	}
	if refusal := got[1].fields; len(refusal) != 3 || refusal[1] == "" {
		t.Errorf("the refusal is %q, want a code, a message and a field", refusal)
	}
}

func TestWhatIsNoQuestionEndsTheProcess(t *testing.T) {
	whole := question("json.text", "a")
	for name, stream := range map[string][]byte{
		"a length that is cut off":  whole[:3],
		"a question that is cut":    whole[:len(whole)-1],
		"a question that is long":   binary.BigEndian.AppendUint32(nil, maxQuestion+1),
		"no fields":                 question(),
		"fields that are too short": {0, 0, 0, 5, 0, 0, 0, 0, 1},
		"a field that is too long":  {0, 0, 0, 8, 0, 0, 0, 1, 0, 0, 0, 9},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			if err := serve(bytes.NewReader(append(bytes.Clone(whole), stream...)), &out); err == nil {
				t.Fatal("there is no error")
			}
			if got := answers(t, out.Bytes()); len(got) != 1 {
				t.Errorf("there are %d answers, want the one to the question before", len(got))
			}
		})
	}
}

// TestAnswersDoNotWaitForMoreQuestions asks one question after the other, as a test
// does that looks at an answer before it goes on.
func TestAnswersDoNotWaitForMoreQuestions(t *testing.T) {
	questions, ask := io.Pipe()
	replies, reply := io.Pipe()
	ended := make(chan error, 1)
	go func() { ended <- serve(questions, reply) }()
	for range 3 {
		if _, err := ask.Write(question("json.text", "a")); err != nil {
			t.Fatal(err)
		}
		var length [4]byte
		if _, err := io.ReadFull(replies, length[:]); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(replies, make([]byte, binary.BigEndian.Uint32(length[:]))); err != nil {
			t.Fatal(err)
		}
	}
	if err := ask.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
}

func TestPrintOperations(t *testing.T) {
	var out strings.Builder
	printOperations(&out)
	if want := "json.payload(raw) -> stored\n"; !strings.Contains(out.String(), want) {
		t.Errorf("the list has no line %q", want)
	}
}
