package differential

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Op is one step of a sequence: a request that both servers get, or something else that
// is done to both of them (Do). Path, the values of Header and Body can hold references,
// see references.go. So a sequence says the same whatever IDs a server has chosen, and can
// be stored as JSON and run again.
type Op struct {
	// N is the number of the step. It stays when the steps before it are taken away, so
	// a reference to another step stays right.
	N int `json:"n"`
	// As is the one who asks: a name in cast.
	As string `json:"as,omitempty"`
	// Method and Path are the request. Path has the query too.
	Method string `json:"method,omitempty"`
	Path   string `json:"path,omitempty"`
	// Header has what differs from an ordinary request. An empty value takes a header away.
	Header map[string]string `json:"header,omitempty"`
	// Body is sent as it is.
	Body string `json:"body,omitempty"`
	// Do names a step that is no request.
	Do Step `json:"do,omitempty"`
	// Seconds belongs to Do.
	Seconds int `json:"seconds,omitempty"`
}

// Step is a step that is no request.
type Step string

const (
	// StepRestart ends both servers with SIGTERM and starts them again.
	StepRestart Step = "restart"
	// StepDeliver waits until no callback of the run is on its way.
	StepDeliver Step = "deliver"
	// StepLeave has the worker clients go that have got tasks over a stream. It does nothing
	// without streams.
	StepLeave Step = "leave"
	// StepRest waits until time changes nothing any more: no task of the run is in
	// progress.
	StepRest Step = "rest"
	// StepUntil sends the request again and again, until its answer is a 200. It is for
	// what the server does by itself, at a time of its own.
	StepUntil Step = "until"
	// StepPass waits until Seconds more seconds and a quarter of the next one have passed
	// since the last StepPass. Whatever a server does at a full second has happened then,
	// and nothing else has.
	StepPass Step = "pass"
	// StepBegin sends the request and goes on without its answer, which the next StepEnd
	// waits for. The server holds such a request until another one lets it go.
	StepBegin Step = "begin"
	// StepEnd waits for the answer of the request that StepBegin has sent.
	StepEnd Step = "end"
)

// base is where every path of the API begins.
const (
	base      = "/v1/codeq"
	tasksPath = "/tasks"
	claimPath = "/tasks/claim"
)

// routes are the patterns of the API. A path belongs to the first one that fits, so the
// fixed ones come before those with a name in them.
var routes = func() []*regexp.Regexp {
	patterns := []string{
		tasksPath, "/tasks/batch", "/tasks/batch/results", claimPath, "/tasks/claim/batch", "/admin/tasks/cleanup",
		"/tasks/{id}", "/tasks/{id}/cancel", "/tasks/{id}/result", "/tasks/{id}/heartbeat", "/tasks/{id}/progress",
		"/tasks/{id}/nack", "/tasks/{id}/defer", "/tasks/{id}/abandon",
		"/admin/tasks/{id}", "/admin/tasks/{id}/requeue",
		"/admin/queues", "/admin/queues/{command}", "/admin/queues/{command}/tasks", "/admin/queues/{command}/pause",
		"/admin/queues/{command}/resume", "/admin/queues/{command}/purge", "/admin/queues/{command}/dlq/requeue",
		"/admin/topics", "/admin/topics/{topicName}", "/topics/{topicName}/publish",
		"/admin/topics/{topicName}/subscriptions", "/admin/topics/{topicName}/subscriptions/{name}",
		"/admin/schedules", "/admin/schedules/{name}", "/admin/schedules/{name}/run",
		"/admin/callbacks", "/admin/callbacks/{id}/redeliver", "/admin/audit", "/whoami", "/raft/status",
		"/admin/cluster/members", "/admin/cluster/members/{id}", "/admin/cluster/transfer",
	}
	compiled := make([]*regexp.Regexp, len(patterns))
	for i, pattern := range patterns {
		compiled[i] = regexp.MustCompile("^" + placeholder.ReplaceAllString(base+pattern, "(?P<$1>[^/]*)") + "$")
	}
	return compiled
}()

var placeholder = regexp.MustCompile(`\{(\w+)\}`)

// named is a part of a pattern that stands for a name.
var named = regexp.MustCompile(`\(\?P<(\w+)>\[\^/\]\*\)`)

// Route returns the method and the pattern of the path of a request, as the OpenAPI
// document writes them. A path that is none of the API is returned as it is.
func (o *Op) Route() string {
	path, _, _ := strings.Cut(o.Path, "?")
	for _, route := range routes {
		if route.MatchString(path) {
			pattern := strings.TrimSuffix(strings.TrimPrefix(route.String(), "^"), "$")
			return o.Method + " " + named.ReplaceAllString(pattern, "{$1}")
		}
	}
	return o.Method + " " + path
}

func (o *Op) String() string {
	if o.Method == "" {
		return fmt.Sprintf("#%d %s %d", o.N, o.Do, o.Seconds)
	}
	words := []string{fmt.Sprintf("#%d %s: %s %s", o.N, o.As, o.Method, o.Path)}
	if o.Do != "" {
		words = append(words, "("+string(o.Do)+")")
	}
	for _, name := range slices.Sorted(maps.Keys(o.Header)) {
		words = append(words, fmt.Sprintf("[%s: %s]", name, o.Header[name]))
	}
	return strings.Join(append(words, short(o.Body, 400)), " ")
}

// Sequence is what a seed becomes.
type Sequence struct {
	Seed uint64 `json:"seed"`
	// Profile names the settings that the servers run with.
	Profile string `json:"profile"`
	Ops     []Op   `json:"ops"`
}

// Read reads a sequence that Write has written.
func Read(r io.Reader) (*Sequence, error) {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	var s Sequence
	if err := decoder.Decode(&s); err != nil {
		return nil, fmt.Errorf("read a sequence: %w", err)
	}
	return &s, nil
}

// JSON returns the sequence with one step on a line.
func (s *Sequence) JSON() string {
	var text strings.Builder
	fmt.Fprintf(&text, "{\"seed\":%d,\"profile\":%q,\"ops\":[", s.Seed, s.Profile)
	for i := range s.Ops {
		if i > 0 {
			text.WriteByte(',')
		}
		text.WriteByte('\n')
		encoder := json.NewEncoder(&text)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(&s.Ops[i]); err != nil {
			return err.Error() // strings and numbers always have a JSON form
		}
	}
	text.WriteString("]}\n")
	return strings.ReplaceAll(text.String(), "\n,", ",")
}

// curl writes a request for a shell, with the token in a variable that has the name of who
// asks. It is for reading and for a server by hand: the IDs in it are those of one run.
func curl(address, token string, r *request) string {
	line := []string{"curl -sS -X " + r.method, quote("http://" + address + r.path)}
	if token != "" {
		line = append(line, `-H "Authorization: Bearer $`+token+`"`)
	}
	for _, name := range slices.Sorted(maps.Keys(r.header)) {
		if name != authorization {
			line = append(line, "-H "+quote(name+": "+r.header.Get(name)))
		}
	}
	if r.body != "" {
		line = append(line, "--data-binary "+quote(short(r.body, 2000)))
	}
	return strings.Join(line, " ")
}

func quote(text string) string { return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'" }

// short cuts a text for a report.
func short(text string, most int) string {
	if len(text) <= most {
		return text
	}
	return fmt.Sprintf("%s… (%d bytes)", text[:most], len(text))
}
