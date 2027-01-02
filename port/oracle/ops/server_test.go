package ops

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
)

func (v vector) status() string { return string(v.Out[0]) }

// clock reads the times of an answer that the clock of a server has decided. The others came with
// the question or were there before, and those have to be the same in both.
type clock struct {
	// now is the time of the request, and from that of the first thing in the store.
	from, now time.Time
	question  string
	// seen are the times, in their order.
	seen []time.Time
}

// clockAhead is how long after a request the clock can still have decided a time, such as the one
// at which a schedule runs next.
const clockAhead = 25 * time.Hour

var (
	timeText = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d)`)
	nextRun  = regexp.MustCompile(`"nextRunAt":"[^"]*(:\d\dZ)"`)
)

// plain writes in place of a time only whether it is a whole second, and what its zone is.
func (c *clock) plain(answer string) string {
	given := timeText.FindAllString(c.question, -1)
	answer = nextRun.ReplaceAllString(answer, `"nextRunAt":"*$1"`)
	return timeText.ReplaceAllStringFunc(answer, func(text string) string {
		at, err := time.Parse(time.RFC3339Nano, text)
		if err != nil || at.Before(c.from) || at.After(c.now.Add(clockAhead)) {
			return text
		}
		for _, other := range given {
			if asked, err := time.Parse(time.RFC3339Nano, other); err == nil && asked.Equal(at) {
				return text
			}
		}
		c.seen = append(c.seen, at)
		if text[len("2026-10-19T12:30:59")] == '.' {
			return "a time" + strings.TrimLeft(text[len("2026-10-19T12:30:59."):], "0123456789")
		}
		return "a second" + text[len("2026-10-19T12:30:59"):]
	})
}

// sameTimes reports the first of the times that are not as far from the request in both. The store
// of the node was filled earlier before the request, and the answer came so long after it.
func sameTimes(vector, node clock, earlier, took time.Duration) string {
	for i := range min(len(vector.seen), len(node.seen)) {
		want, got := vector.seen[i].Sub(vector.now), node.seen[i].Sub(node.now)
		switch {
		case want < 0 && got < 0: // the store was filled before the request, and nobody knows how long
		case want >= 0 && got > want-2*time.Second-earlier && got < want+2*time.Second+took:
		default:
			return fmt.Sprintf("%v after the request the time %d of the vector, and %v after it that of the node", want, i+1, got)
		}
	}
	return ""
}

// sameRecords compares what a request has left in the trail with what the calls of a vector say.
func sameRecords(t *testing.T, v vector, asked []byte, records []audit.Record) {
	t.Helper()
	var calls []struct {
		Call string `json:"call"`
		With struct {
			Record  audit.Record `json:"record"`
			Refused bool         `json:"refused"`
		} `json:"with"`
	}
	if err := json.Unmarshal(asked, &calls); err != nil {
		t.Fatal(err)
	}
	got, want := slices.Clone(records), []audit.Record{}
	for _, c := range calls {
		if c.Call == "AppendAudit" && !c.With.Refused {
			want = append(want, c.With.Record)
		}
	}
	for _, all := range [][]audit.Record{got, want} {
		for i := range all {
			r := &all[i]
			r.ID, r.At = "", time.Time{}
			if id, made := r.Detail[audit.DetailTaskID].(string); made && generated.MatchString(id) {
				r.Detail[audit.DetailTaskID] = "*"
			}
			if at, given := r.Detail[audit.DetailBefore].(string); given && !strings.Contains(fmt.Sprintf("%s", v.In), at) {
				r.Detail[audit.DetailBefore] = "*"
			}
			if len(r.RequestID) == 32 && !strings.Contains(fmt.Sprintf("%s", v.In), r.RequestID) {
				r.RequestID = "new"
			}
		}
	}
	if len(got) != len(want) || len(got) > 0 && !reflect.DeepEqual(got, want) {
		t.Errorf("%s %.300q leaves another record\n  node   %+v\n  vector %+v", v.Op, v.In, got, want)
	}
}

// same sends the request of a vector to the node, and compares everything that the vector has but
// what was asked of the store.
func (n *node) same(v vector) {
	n.t.Helper()
	n.prepare()
	started := time.Now()
	got := n.answer(v)
	took := time.Since(started)
	n.changed = v.In[0][0] != 'G' && got[0] < "300"
	want := make([]string, len(got))
	for i := range got {
		want[i] = string(v.Out[i])
	}
	got[1] = n.samePage(got[1], want[1])
	question := fmt.Sprintf("%s", v.In)
	node, world := clock{from: nodesBegan, now: n.began, question: question}, clock{from: theTime, now: theNow, question: question}
	got[1], want[1] = node.plain(got[1]), world.plain(want[1])
	if !slices.Equal(got, want) {
		n.t.Errorf("%s %.300q\n  node   %.2000q\n  vector %.2000q", v.Op, v.In, got, want)
	} else if other := sameTimes(world, node, n.began.Sub(n.filled), took); other != "" {
		n.t.Errorf("%s %.300q: %s\n  %.2000q", v.Op, v.In, other, got)
	}
	sameRecords(n.t, v, v.Out[len(v.Out)-1], n.left())
}

// nodesBegan is before every time that a node decides in these tests.
var nodesBegan = time.Now().Add(-time.Second)

// TestARealServerAnswersTheSame sends the requests of the vectors to a node with a store.
func TestARealServerAnswersTheSame(t *testing.T) {
	// A server without a validator for workers is another one.
	var withoutWorkers []vector
	t.Run("with workers", func(t *testing.T) {
		real := realServer(t)
		subjects := stored(t)
		for _, v := range slices.Concat(subjects["requests"], subjects["access"]) {
			switch {
			case !strings.HasPrefix(v.Op, "http."):
			case v.Op == "http.access" && string(v.In[4]) == "none":
				withoutWorkers = append(withoutWorkers, v)
			default:
				real.same(v)
			}
		}
	})
	t.Run("without workers", func(t *testing.T) {
		if len(withoutWorkers) == 0 {
			t.Fatal("no vector is for such a server")
		}
		real := serverWithoutWorkers(t)
		for _, v := range withoutWorkers {
			real.same(v)
		}
	})
}
