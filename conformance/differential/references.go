package differential

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A reference stands in a step for something that is known only when the step runs:
//
//	{{run}}            the name of the run. The tenants are {{run}}-a and {{run}}-b
//	{{hook}}           where the receiver of the callbacks listens, as http://host:port
//	{{held:3}}         a task that a worker of the run holds, as far as the answers say:
//	                   the one with this number, counted around the list of them
//	{{mine:3}}         the same, of those that the one who asks holds
//	{{claimed:3}}      a task that was claimed at some time
//	{{created:3}}      a task that was created at some time
//	{{failed:3}}       a task that ended in the dead-letter queue at some time
//	{{callback:3}}     a callback from a listing
//	{{id:12:0}}        the first ID in the answer to step 12
//	{{cursor:12}}      the nextCursor in the answer to step 12
//	{{now+60}}         the time of the step and 60 seconds, without a fraction
//	{{nano+60}}        the same, with a fraction
//	{{zone+60}}        the same, as a clock in +05:30 shows it
//	{{after:12}}       a time between step 12 and the one behind it
//	{{month+6}}        the number of the month in half a year
//	{{repeat:9:x}}     a text again and again
//	{{hex:ff}}         bytes that JSON has no form for
//
// Both servers get the same bytes, except for IDs and cursors. Each of them gets its own.
var reference = regexp.MustCompile(`\{\{([a-z]+)([:+-]?)([^{}]*)\}\}`)

// dead is the state of a task in the dead-letter queue, and what a server says became of it.
// delayed is the state of one that is not visible yet.
const (
	dead    = "dlq"
	delayed = "delayed"
)

// nothing is what a reference to a task becomes when there is none.
const nothing = "no-such-task"

// found says where an ID came from: the step, and its place in the answer.
type found struct {
	op, item int
	id       string
	// by is the one who asked in that step.
	by string
}

// memory is what one server has answered in a run.
type memory struct {
	created, claimed, held, failed, callbacks []found
	ids                                       map[int][]string
	cursors                                   map[int]string
	ended                                     map[int]time.Time
}

func newMemory() *memory {
	return &memory{ids: map[int][]string{}, cursors: map[int]string{}, ended: map[int]time.Time{}}
}

// expansion fills in the references of one step for one server.
type expansion struct {
	as   string
	run  string
	hook string
	at   time.Time
	mem  *memory
	// pinned has every reference that counts through a list, as the {{id:..}} that it
	// became. The list changes when steps are taken away, and that one does not.
	pinned map[string]string
}

func (e *expansion) expand(text string) string {
	return reference.ReplaceAllStringFunc(text, func(whole string) string {
		parts := reference.FindStringSubmatch(whole)
		value, known := e.value(whole, parts[1], parts[2], parts[3])
		if !known {
			return whole
		}
		return value
	})
}

func (e *expansion) value(whole, name, sign, argument string) (string, bool) {
	switch name {
	case "run":
		return e.run, true
	case "hook":
		return e.hook, true
	case "now", "nano", "zone", "month":
		return e.time(name, sign, argument)
	case "repeat":
		count, text, _ := strings.Cut(argument, ":")
		n, err := strconv.Atoi(count)
		return strings.Repeat(text, max(n, 0)), err == nil
	case "hex":
		raw, err := hex.DecodeString(argument)
		return string(raw), err == nil
	default:
		return e.remembered(whole, name, argument)
	}
}

func (e *expansion) time(name, sign, argument string) (string, bool) {
	n, err := strconv.Atoi(argument)
	if err != nil {
		return "", false
	}
	if sign == "-" {
		n = -n
	}
	at := e.at.UTC().Add(time.Duration(n) * time.Second)
	switch name {
	case "month":
		return strconv.Itoa((int(e.at.UTC().Month())+n-1)%12 + 1), true
	case "nano":
		return at.Format(time.RFC3339Nano), true
	case "zone":
		return at.Truncate(time.Second).In(time.FixedZone("", 19800)).Format(time.RFC3339), true
	default:
		return at.Truncate(time.Second).Format(time.RFC3339), true
	}
}

func (e *expansion) remembered(whole, name, argument string) (string, bool) {
	first, second, _ := strings.Cut(argument, ":")
	n, err := strconv.Atoi(first)
	if err != nil {
		return "", false
	}
	switch name {
	case "cursor":
		return e.mem.cursors[n], true
	case "after":
		return e.mem.ended[n].Add(time.Microsecond).UTC().Format(time.RFC3339Nano), true
	case "id":
		item, _ := strconv.Atoi(second)
		if ids := e.mem.ids[n]; item < len(ids) && ids[item] != "" {
			return ids[item], true
		}
		return nothing, true
	}
	list, known := e.mem.list(name, e.as)
	if !known {
		return "", false
	}
	if len(list) == 0 {
		return nothing, true
	}
	chosen := list[n%len(list)]
	e.pinned[whole] = fmt.Sprintf("{{id:%d:%d}}", chosen.op, chosen.item)
	return chosen.id, true
}

func (m *memory) list(name, as string) ([]found, bool) {
	switch name {
	case "mine":
		own := []found{}
		for i := range m.held {
			if m.held[i].by == as {
				own = append(own, m.held[i])
			}
		}
		return own, true
	case "created":
		return m.created, true
	case "claimed":
		return m.claimed, true
	case "held":
		return m.held, true
	case "failed":
		return m.failed, true
	case "callback":
		return m.callbacks, true
	default:
		return nil, false
	}
}

// learn reads an answer.
func (m *memory) learn(op *Op, path string, a *answer) {
	m.ended[op.N] = a.end
	if a.status >= 300 {
		return
	}
	var body answered
	if json.Unmarshal(a.body, &body) != nil {
		return // an answer without a body, or a list: nothing to remember
	}
	m.cursors[op.N] = body.NextCursor
	switch op.Route() {
	case "POST " + base + "/tasks", "POST " + base + "/admin/schedules/{name}/run":
		m.add(&m.created, op, body.ID)
	case "POST " + base + "/tasks/batch", "POST " + base + "/topics/{topicName}/publish":
		m.add(&m.created, op, body.taskIDs()...)
	case "POST " + base + claimPath, "POST " + base + claimPath + "/batch":
		ids := body.taskIDs()
		if body.ID != "" {
			ids = []string{body.ID}
		}
		m.add(&m.claimed, op, ids...)
		m.add(&m.held, op, ids...)
	case "GET " + base + "/admin/callbacks":
		for _, callback := range body.Callbacks {
			m.ids[op.N] = append(m.ids[op.N], callback.ID)
			m.callbacks = append(m.callbacks, found{op.N, len(m.ids[op.N]) - 1, callback.ID, op.As})
		}
	default:
		m.release(op, path, &body)
	}
}

// answered has the fields of an answer that later steps can refer to.
type answered struct {
	ID         string `json:"id"`
	NextCursor string `json:"nextCursor"`
	Status     string `json:"status"`
	Tasks      []struct {
		ID string `json:"id"`
	} `json:"tasks"`
	Results []struct {
		Task struct {
			ID string `json:"id"`
		} `json:"task"`
		TaskID string           `json:"taskId"`
		Result *json.RawMessage `json:"result"`
	} `json:"results"`
	Callbacks []struct {
		ID string `json:"id"`
	} `json:"callbacks"`
}

func (b *answered) taskIDs() []string {
	ids := make([]string, 0, len(b.Tasks)+len(b.Results))
	for i := range b.Tasks {
		ids = append(ids, b.Tasks[i].ID)
	}
	for i := range b.Results {
		ids = append(ids, b.Results[i].Task.ID)
	}
	return ids
}

// add remembers the IDs of an answer. An ID that is in the list already stays where it is.
func (m *memory) add(list *[]found, op *Op, ids ...string) {
	m.ids[op.N] = ids
	for item, id := range ids {
		if id != "" && !holds(*list, id) {
			*list = append(*list, found{op.N, item, id, op.As})
		}
	}
}

func holds(list []found, id string) bool {
	for i := range list {
		if list[i].id == id {
			return true
		}
	}
	return false
}

// release takes the tasks from the list of those that are held whose delivery an answer
// has ended.
func (m *memory) release(op *Op, path string, body *answered) {
	switch op.Route() {
	case "POST " + base + "/tasks/{id}/result", "POST " + base + "/tasks/{id}/nack",
		"POST " + base + "/tasks/{id}/defer", "POST " + base + "/tasks/{id}/abandon":
		id := strings.Split(strings.TrimPrefix(path, base+"/tasks/"), "/")[0]
		m.drop(id, body.Status == "FAILED" || body.Status == dead)
	case "POST " + base + "/tasks/batch/results":
		for i := range body.Results {
			if body.Results[i].Result != nil {
				m.drop(body.Results[i].TaskID, strings.Contains(string(*body.Results[i].Result), `"FAILED"`))
			}
		}
	}
}

func (m *memory) drop(id string, failed bool) {
	for i := range m.held {
		if m.held[i].id != id {
			continue
		}
		if failed {
			m.failed = append(m.failed, m.held[i])
		}
		m.held = append(m.held[:i:i], m.held[i+1:]...)
		return
	}
}
