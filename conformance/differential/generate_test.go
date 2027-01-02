package differential

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
)

func TestASeedGivesTheSameSequence(t *testing.T) {
	t.Parallel()
	for seed := range uint64(200) {
		for _, sequenceOf := range []func(uint64) *Sequence{SequenceOf, GenerateTimed} {
			one, other := sequenceOf(seed), sequenceOf(seed)
			if !reflect.DeepEqual(one, other) {
				t.Fatalf("seed %d gives two sequences", seed)
			}
		}
	}
	if reflect.DeepEqual(SequenceOf(0).Ops, SequenceOf(1).Ops) {
		t.Error("the seeds 0 and 1 give the same sequence")
	}
}

// notGenerated are the operations of the API that no sequence has, and why.
var notGenerated = map[string]string{
	"POST " + base + "/admin/cluster/backup": "the tests take a backup after each sequence",
	"GET /version":                           "it says which build the server is",
}

// TestTheSequencesHaveEveryOperation fails when the API gets an operation that the
// generator does not know.
func TestTheSequencesHaveEveryOperation(t *testing.T) {
	t.Parallel()
	generated := map[string]int{}
	for seed := range uint64(600) {
		sequence := SequenceOf(seed)
		for i := range sequence.Ops {
			generated[sequence.Ops[i].Route()]++
		}
	}
	documented := map[string]bool{}
	for _, operation := range openapi.API(t).Operations {
		name := operation.Method + " " + operation.Path
		documented[name] = true
		if generated[name] == 0 && notGenerated[name] == "" {
			t.Errorf("no sequence has %s", name)
		}
	}
	for name := range notGenerated {
		if !documented[name] || generated[name] > 0 {
			t.Errorf("%s does not belong in the list of what is not generated", name)
		}
	}
}

// A step that waits takes longer than the second in which both servers have to answer.
func TestNoStepWaits(t *testing.T) {
	t.Parallel()
	// A number that is too large, or has a fraction, is refused at once.
	waits := regexp.MustCompile(`(?i)"waitSeconds":[1-9]\d{0,3}[,}]|waitSeconds=[1-9]`)
	// The jitter of a schedule may be short, because its slots are far away.
	ends := regexp.MustCompile(`(?i)"(?:lease|extend|delay|retention|dlqRetention|base|max)Seconds":[1-9]\d?[,}]`)
	for seed := range uint64(300) {
		for _, sequence := range []*Sequence{SequenceOf(seed), generateSharded(seed), generateStreamed(seed)} {
			for i := range sequence.Ops {
				if text := sequence.Ops[i].Path + sequence.Ops[i].Body; waits.MatchString(text) {
					t.Errorf("seed %d of %s waits: %s", seed, sequence.Profile, text)
				} else if ends.MatchString(text) {
					t.Errorf("seed %d of %s has a time that ends while the servers run: %s", seed, sequence.Profile, text)
				}
			}
		}
	}
}

func TestEveryTimedSequenceHasItsPauses(t *testing.T) {
	t.Parallel()
	for seed := range uint64(20) {
		sequence, restarts := GenerateTimed(seed), 0
		for i := range sequence.Ops {
			op := &sequence.Ops[i]
			if op.Do == StepRestart {
				restarts++
			}
			if strings.Contains(op.Path, "{{id:-") {
				t.Errorf("seed %d: step %v names a step by its distance", seed, op)
			}
		}
		if last := sequence.Ops[0].Do; last != StepPass || restarts > 1 {
			t.Errorf("seed %d begins with %q and has %d restarts", seed, last, restarts)
		}
	}
}

func TestReferences(t *testing.T) {
	t.Parallel()
	mem := newMemory()
	answers := func(n int, as, route, body string) {
		method, path, _ := strings.Cut(route, " ")
		op := Op{N: n, As: as, Method: method, Path: base + path}
		mem.learn(&op, op.Path, &answer{status: 200, body: []byte(body), end: matching(t, 0).windows[judge][0].end})
	}
	answers(1, producer, "POST /tasks", `{"id":"one"}`)
	answers(2, producer, "POST /tasks/batch", `{"results":[{"task":{"id":"two"}},{"error":"no"},{"task":{"id":"three"}}]}`)
	answers(3, worker, "POST /tasks/claim", `{"id":"two"}`)
	answers(4, second, "POST /tasks/claim/batch", `{"tasks":[{"id":"one"},{"id":"three"}]}`)
	answers(5, second, "POST /tasks/one/result", `{"status":"FAILED"}`)
	answers(6, admin, "GET /admin/queues", `{"nextCursor":"next"}`)
	e := &expansion{as: second, run: "run9", hook: "http://h", mem: mem, at: mem.ended[1], pinned: map[string]string{}}
	for text, want := range map[string]string{
		"{{run}}-a":         "run9-a",
		"{{created:0}}":     "one",
		"{{created:4}}":     "two",
		"{{held:0}}":        "two",
		"{{mine:0}}":        "three",
		"{{mine:7}}":        "three",
		"{{claimed:1}}":     "one",
		"{{failed:0}}":      "one",
		"{{callback:0}}":    nothing,
		"{{id:2:2}}":        "three",
		"{{id:2:1}}":        nothing,
		"{{id:77:0}}":       nothing,
		"{{cursor:6}}":      "next",
		"{{now+60}}":        "2026-12-25T10:01:21Z",
		"{{now-1}}":         "2026-12-25T10:00:20Z",
		"{{zone+0}}":        "2026-12-25T15:30:21+05:30",
		"{{month+6}}":       "6",
		"{{after:1}}":       "2026-12-25T10:00:22.000000999Z",
		"{{repeat:3:ab}}":   "ababab",
		"{{repeat:2:{}}[}}": "{{repeat:2:{}}[}}",
		"{{hex:ff}}":        "\xff",
		"{{unknown}}":       "{{unknown}}",
	} {
		if got := e.expand(text); got != want {
			t.Errorf("%s becomes %q, want %q", text, got, want)
		}
	}
	if got := e.pinned["{{mine:7}}"]; got != "{{id:4:1}}" {
		t.Errorf("{{mine:7}} is pinned to %q", got)
	}
}

func TestASequenceCanBeStored(t *testing.T) {
	t.Parallel()
	for seed := range uint64(300) {
		sequence := SequenceOf(seed)
		text := sequence.JSON()
		got, err := Read(strings.NewReader(text))
		if err != nil {
			t.Fatalf("seed %d: %v\n%s", seed, err, text)
		}
		if !reflect.DeepEqual(got, sequence) {
			t.Fatalf("seed %d is another sequence after it was stored", seed)
		}
	}
	if _, err := Read(strings.NewReader(`{"steps":[]}`)); err == nil {
		t.Error("a sequence with an unknown field is read")
	}
}

func TestRoute(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]string{
		"/tasks":                     "/tasks",
		"/tasks/claim":               "/tasks/claim",
		"/tasks/{{held:1}}/result":   "/tasks/{id}/result",
		"/admin/queues/a?state=dlq":  "/admin/queues/{command}",
		"/admin/topics/a/b":          "/admin/topics/a/b",
		"/tasks/batch/results?x=1/2": "/tasks/batch/results",
	} {
		op := Op{Method: "GET", Path: base + path}
		if got := op.Route(); got != "GET "+base+want {
			t.Errorf("the route of %s is %s", path, got)
		}
	}
}
