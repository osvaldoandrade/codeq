package differential

import (
	"strings"
	"testing"
	"time"
)

func TestShrink(t *testing.T) {
	t.Parallel()
	ops := make([]Op, 40)
	for i := range ops {
		ops[i] = Op{N: i + 1, As: admin, Method: "GET", Path: base + "/whoami?a=1&b=2"}
	}
	ops[11] = Op{N: 12, As: producer, Method: "POST", Path: base + "/tasks", Body: `{"x":1,"list":[{"a":1},{"needed":{"y":1,"z":2}}]}`, Header: map[string]string{"X-A": "1", "X-B": "2"}}
	ops[22] = Op{N: 23, As: worker, Method: "POST", Path: base + "/tasks/{{held:5}}/nack"}
	// It fails as long as there is the field, and a nack for the task of step 12.
	runs := 0
	s := &shrinker{until: time.Now().Add(time.Minute), fails: func(ops []Op) bool {
		runs++
		field := -1
		for i := range ops {
			if strings.Contains(ops[i].Body, `"z":2`) && ops[i].Header["X-B"] != "" {
				field = i
			}
			if field >= 0 && (strings.Contains(ops[i].Path, "{{id:12:0}}") || strings.Contains(ops[i].Path, "{{held:5}}") && len(ops) > 20) {
				return true
			}
		}
		return false
	}}
	small := s.shrink(ops, &Outcome{At: 30, pinned: map[int]map[string]string{23: {"{{held:5}}": "{{id:12:0}}"}}})
	if len(small) != 2 || small[0].Body != `{"list":[{"needed":{"z":2}}]}` || len(small[0].Header) != 1 || small[1].Path != base+"/tasks/{{id:12:0}}/nack" {
		t.Errorf("after %d runs these are left: %v", runs, small)
	}
}

func TestShrinkKeepsTheSceneThatFailed(t *testing.T) {
	t.Parallel()
	sequence, runs := GenerateTimed(0), 0
	s := &shrinker{until: time.Now().Add(time.Minute), fails: func(ops []Op) bool {
		runs++
		has := false
		for i := range ops {
			has = has || strings.Contains(ops[i].Body, `"s11"`)
			if runs == 1 && strings.Contains(ops[i].Body, `"s12"`) {
				t.Error("the first try has another scene in it")
			}
		}
		return has
	}}
	small := s.shrink(sequence.Ops, &Outcome{Found: []string{`value of tasks: q command="s11" tenant="run1-a"`}})
	if len(small) != 1 {
		t.Errorf("%d steps are left", len(small))
	}
}

func TestShrinkEndsInTime(t *testing.T) {
	t.Parallel()
	s := &shrinker{until: time.Now().Add(-time.Second), fails: func([]Op) bool {
		t.Error("it runs a sequence after its time")
		return false
	}}
	if ops := SequenceOf(1).Ops; len(s.shrink(ops, &Outcome{})) != len(ops) {
		t.Error("it took a step away without a run")
	}
}
