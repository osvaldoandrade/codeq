//go:build chaos && unix

package chaos

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
)

// What the workload sends.
const (
	commandMain  = "chaos-main"
	commandDedup = "chaos-dedup"
	// Each of these is the command of a schedule, and the schedule's name.
	commandTick    = "chaos-tick"
	commandCatchUp = "chaos-catch-up"
	// The tasks of these two share concurrency keys. commandOrdered is the name of
	// a topic too, which makes its queue an ordered one.
	commandKeyed   = "chaos-keyed"
	commandOrdered = "chaos-ordered"

	leaseSeconds     = 3
	claimWaitSeconds = 1
	// requestTimeout bounds one request. A client that waits longer than
	// this gives up and records an unknown outcome, as a real one would.
	requestTimeout = 4 * time.Second
	// maxAttempts keeps a task alive through any number of nacks and
	// expired leases a run can produce; poisonAttempts lets a task that is
	// always nacked reach the dead-letter queue quickly.
	maxAttempts    = 100
	poisonAttempts = 3
)

var (
	workloadCommands = []string{commandMain, commandDedup, commandTick, commandCatchUp, commandKeyed, commandOrdered}
	// scheduleCommands are the ones that schedules enqueue into.
	scheduleCommands = []string{commandTick, commandCatchUp}
)

// counters are the numbers every client of a run draws from.
type counters struct {
	deliveries atomic.Int64
	tokens     atomic.Int64
}

// api is the HTTP client of one goroutine of the harness. Every call that
// the invariants are about is appended to the history; reads the harness
// makes for itself are not. Clients of one run share the history and the
// counters and each keep their own connections.
type api struct {
	cluster  *Cluster
	history  *History
	receiver *receiver
	env      *environment
	count    *counters
	http     *http.Client
}

func newAPI(c *Cluster, h *History, r *receiver, env *environment) *api {
	return &api{cluster: c, history: h, receiver: r, env: env, count: &counters{}, http: env.client()}
}

// session returns a client for another goroutine of the same run.
func (a *api) session() *api {
	s := *a
	s.http = a.env.client()
	return &s
}

// close gives the client's idle connections back.
func (a *api) close() { a.http.CloseIdleConnections() }

// wireTask is a task as the server encodes it.
type wireTask struct {
	ID                string    `json:"id"`
	Command           string    `json:"command"`
	Payload           string    `json:"payload"`
	Status            string    `json:"status"`
	WorkerID          string    `json:"workerId"`
	LeaseUntil        string    `json:"leaseUntil"`
	Attempts          int       `json:"attempts"`
	Deferrals         int       `json:"deferrals"`
	MaxAttempts       int       `json:"maxAttempts"`
	DeduplicationKey  string    `json:"deduplicationKey"`
	Webhook           string    `json:"webhook"`
	LastKnownLocation string    `json:"lastKnownLocation"`
	Error             string    `json:"error"`
	CreatedAt         time.Time `json:"createdAt"`
	UpdatedAt         time.Time `json:"updatedAt"`
	CancelRequestedAt string    `json:"cancelRequestedAt"`
	CancelReason      string    `json:"cancelReason"`
	ConcurrencyKey    string    `json:"concurrencyKey"`
	ConcurrencyLimit  int       `json:"concurrencyLimit"`
	MessageID         string    `json:"messageId"`
	Subscription      string    `json:"subscription"`
	// Recipients are the subscriptions a message was for, in the groups whose
	// tasks were stored together.
	Recipients [][]string `json:"recipients"`
}

// payload is what every create and every publish of the workload carries: the
// key of the create or of the message, and whether workers must refuse the task
// until it is dead-lettered. The tasks of a message share their payload, so the
// key of a message has a field of its own: two tasks with the same K are one
// create that was done twice.
type payload struct {
	K      string `json:"k,omitempty"`
	M      string `json:"m,omitempty"`
	Poison bool   `json:"poison,omitempty"`
}

func (w wireTask) payload() payload {
	var p payload
	_ = json.Unmarshal([]byte(w.Payload), &p)
	return p
}

func (w wireTask) view() Task {
	return Task{
		ID: w.ID, Command: w.Command, Logical: w.payload().K, Status: w.Status,
		WorkerID: w.WorkerID, LeaseUntil: w.LeaseUntil, Attempts: w.Attempts, Deferrals: w.Deferrals, MaxAttempts: w.MaxAttempts,
		DedupKey: w.DeduplicationKey, Webhook: w.Webhook, Location: w.LastKnownLocation, Error: w.Error,
		CreatedAt: w.CreatedAt.UTC(), UpdatedAt: w.UpdatedAt.UTC(),
		CancelRequestedAt: w.CancelRequestedAt, CancelReason: w.CancelReason,
		ConcurrencyKey: w.ConcurrencyKey, ConcurrencyLimit: w.ConcurrencyLimit,
		Message: w.payload().M, MessageID: w.MessageID, Subscription: w.Subscription, Recipients: w.recipients(),
	}
}

// recipients writes the recipients of a message as a Task has them.
func (w wireTask) recipients() string {
	groups := make([]string, len(w.Recipients))
	for i, names := range w.Recipients {
		groups[i] = strings.Join(names, ",")
	}
	return strings.Join(groups, "|")
}

// answer is what came back from one request.
type answer struct {
	status int
	body   []byte
	err    error
}

// The codes of an answer that says nothing was written (docs/errors.md): there
// is no leader to write now, the cluster does not offer the request, or the
// data volume of the leader takes no new task.
const (
	leaderUnavailable = "leader_unavailable"
	quorumAtRisk      = "quorum_at_risk"
	storageCapacity   = "storage_capacity"
)

// outcome classifies an answer. 403, 404, 409 and feature_unavailable are
// refusals the server computes from its state before it writes, and
// leader_unavailable says that it could not write. Every other answer that is
// not a 2xx leaves the outcome open: any other 5xx, a timeout, a broken
// connection.
func (a answer) outcome() Outcome {
	switch {
	case a.err != nil:
		return Unknown
	case a.status >= 200 && a.status < 300:
		return Ack
	case a.status == http.StatusForbidden || a.status == http.StatusNotFound || a.status == http.StatusConflict:
		return Rejected
	case a.status == http.StatusServiceUnavailable && a.reason() == featureUnavailable:
		return Rejected
	case a.status == http.StatusServiceUnavailable && a.reason() == leaderUnavailable:
		return NotWritten
	case a.status == http.StatusTooManyRequests && a.reason() == storageCapacity:
		return NotWritten
	default:
		return Unknown
	}
}

var addressPattern = regexp.MustCompile(`(https?://)?(127\.0\.0\.1|localhost|\[::1\]):\d+`)

// reason is a short, stable description of a failed request: the server's
// error text, or the kind of transport failure, without addresses.
func (a answer) reason() string {
	if a.err != nil {
		return transportReason(a.err)
	}
	if a.status >= 200 && a.status < 300 {
		return ""
	}
	var body struct {
		Error string `json:"error"`
	}
	text := strings.TrimSpace(string(a.body))
	if json.Unmarshal(a.body, &body) == nil && body.Error != "" {
		text = body.Error
	}
	if len(text) > 160 {
		text = text[:160]
	}
	return addressPattern.ReplaceAllString(text, "<peer>")
}

// connectionRefused is the reason of a request to a node that does not run.
const connectionRefused = "connection refused"

func transportReason(err error) string {
	var netErr net.Error
	switch {
	case outOfPorts(err):
		return "environment: out of ephemeral ports"
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		return "timeout"
	case errors.Is(err, syscall.ECONNREFUSED):
		return connectionRefused
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE):
		return "connection lost"
	default:
		return addressPattern.ReplaceAllString(err.Error(), "<peer>")
	}
}

// begin waits for the run's rate limit and stamps the operation's start, so
// that the wait is not counted as time the request spent on the wire.
func (a *api) begin(op Op) Op {
	a.env.throttle()
	op.Start = time.Now()
	return op
}

// fetch performs one read the harness makes for itself.
func (a *api) fetch(node, path string) answer {
	a.env.throttle()
	return a.send(node, http.MethodGet, path, producerToken, nil, requestTimeout)
}

// send performs one request against a node. The answer's body is always
// read to its end and closed, so the connection can carry the next request.
func (a *api) send(node, method, path, token string, body any, timeout time.Duration) answer {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return answer{err: err}
		}
		reader = bytes.NewReader(encoded)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, a.cluster.nodes[node].url()+path, reader)
	if err != nil {
		return answer{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return answer{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return answer{err: err}
	}
	return answer{status: resp.StatusCode, body: raw}
}

// record completes op with the answer and appends it to the history.
func (a *api) record(op Op, ans answer) Op {
	op.End = time.Now()
	op.Outcome, op.Status, op.Error = ans.outcome(), ans.status, ans.reason()
	op.Seq = a.history.Append(op)
	return op
}

// createSpec describes one create of the workload.
type createSpec struct {
	Logical  string
	Command  string
	TaskID   string
	IdemKey  string
	DedupKey string
	// Key is the concurrency key and KeyLimit its limit; zero sends none.
	Key      string
	KeyLimit int
	Poison   bool
	// DelaySeconds is how long nobody may claim the task.
	DelaySeconds int
	// Timeout bounds the request; zero means requestTimeout.
	Timeout time.Duration
}

// repeats reports whether the create says which task it is about, so that a client may
// send it again whatever became of it.
func (spec createSpec) repeats() bool { return spec.TaskID != "" || spec.IdemKey != "" }

// body is the create as the server reads it. The receiver says whether it names a
// webhook.
func (spec createSpec) body(r *receiver) map[string]any {
	attempts := maxAttempts
	if spec.Poison {
		attempts = poisonAttempts
	}
	body := map[string]any{
		"command":     spec.Command,
		"payload":     payload{K: spec.Logical, Poison: spec.Poison},
		"maxAttempts": attempts,
	}
	for field, value := range map[string]string{
		"taskId": spec.TaskID, "idempotencyKey": spec.IdemKey, "deduplicationKey": spec.DedupKey, "concurrencyKey": spec.Key,
		"webhook": r.webhook(spec.Logical),
	} {
		if value != "" {
			body[field] = value
		}
	}
	for field, value := range map[string]int{"delaySeconds": spec.DelaySeconds, "concurrencyLimit": spec.KeyLimit} {
		if value > 0 {
			body[field] = value
		}
	}
	return body
}

// op is the create in the history, before it is sent.
func (spec createSpec) op(client, node string) Op {
	return Op{
		Kind: KindCreate, Client: client, Node: node,
		Logical: spec.Logical, Command: spec.Command, TaskID: spec.TaskID, IdemKey: spec.IdemKey, DedupKey: spec.DedupKey,
	}
}

// Create sends one POST /tasks and records it.
func (a *api) Create(client, node string, spec createSpec) Op {
	op := a.begin(spec.op(client, node))
	ans := a.send(node, http.MethodPost, "/v1/codeq/tasks", producerToken, spec.body(a.receiver), cmp.Or(spec.Timeout, requestTimeout))
	op.Task = decodeTask(&ans)
	return a.record(op, ans)
}

// CreateBatch sends one POST /tasks/batch and records each create of it by itself.
func (a *api) CreateBatch(client, node string, specs []createSpec) []Op {
	bodies := make([]any, len(specs))
	for i, spec := range specs {
		bodies[i] = spec.body(a.receiver)
	}
	sent := a.begin(Op{}).Start
	answers := itemAnswers(a.send(node, http.MethodPost, "/v1/codeq/tasks/batch", producerToken, map[string]any{"tasks": bodies}, requestTimeout), len(specs))
	ops := make([]Op, len(specs))
	for i, spec := range specs {
		op := spec.op(client, node)
		op.Batched, op.Start, op.Task = true, sent, decodeTask(&answers[i])
		ops[i] = a.record(op, answers[i])
	}
	return ops
}

// itemAnswers returns what a batch of n creates says of each, as the answer to a create
// that came alone. A batch that is refused as a whole says the same of all.
func itemAnswers(whole answer, n int) []answer {
	answers := slices.Repeat([]answer{whole}, n)
	if whole.outcome() != Ack {
		return answers
	}
	var body struct {
		Results []json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(whole.body, &body); err != nil || len(body.Results) != n {
		whole.err = fmt.Errorf("status %d with a body that is not the outcome of %d creates: %.80q", whole.status, n, whole.body)
		return slices.Repeat([]answer{whole}, n)
	}
	for i, raw := range body.Results {
		var item struct {
			Task  json.RawMessage `json:"task"`
			Error string          `json:"error"`
		}
		answers[i].err = json.Unmarshal(raw, &item)
		answers[i].body = item.Task
		if item.Error != "" {
			answers[i].status, answers[i].body = apierror.Status(item.Error), raw
		}
	}
	return answers
}

func TestItemAnswers(t *testing.T) {
	const task, noLeader = `{"task":{"id":"a"}}`, `{"error":"leader_unavailable","message":"repeat it"}`
	for name, tc := range map[string]struct {
		status int
		body   string
		want   []Outcome
	}{
		"each create has its own":                 {200, `{"results":[` + task + `,` + noLeader + `,{"error":"outcome_unknown"},{"error":"task_id_conflict"}]}`, []Outcome{Ack, NotWritten, Unknown, Rejected}},
		"no leader took the batch":                {503, noLeader, []Outcome{NotWritten, NotWritten}},
		"an answer for another number of creates": {200, `{"results":[` + task + `]}`, []Outcome{Unknown, Unknown}},
	} {
		var got []Outcome
		for _, ans := range itemAnswers(answer{status: tc.status, body: []byte(tc.body)}, len(tc.want)) {
			if task := decodeTask(&ans); (task != nil) != (ans.outcome() == Ack) {
				t.Errorf("%s: %s with the task %v", name, ans.outcome(), task)
			}
			got = append(got, ans.outcome())
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// decodeTask returns the task of a 2xx answer. An acknowledgement whose
// body is not a task is not one the client can use, so it becomes unknown.
func decodeTask(ans *answer) *Task {
	if ans.outcome() != Ack || ans.status == http.StatusNoContent {
		return nil
	}
	var w wireTask
	if err := json.Unmarshal(ans.body, &w); err != nil || w.ID == "" {
		ans.err = fmt.Errorf("status %d with a body that is not a task: %.80q", ans.status, ans.body)
		return nil
	}
	t := w.view()
	return &t
}

// claimed is a task a worker holds, with what the worker needs to act on it.
type claimed struct {
	delivery string
	task     Task
	poison   bool
	// sent is when the claim was sent: the lease cannot be older.
	sent time.Time
}

// Claim sends one long-poll claim and records it. The second value is nil
// when the claim returned no task.
func (a *api) Claim(client, node string, worker int, commands []string) (Op, *claimed) {
	body := map[string]any{"commands": commands, "leaseSeconds": leaseSeconds, "waitSeconds": claimWaitSeconds}
	op := a.begin(Op{Kind: KindClaim, Client: client, Node: node, Worker: workerName(worker), LeaseSeconds: leaseSeconds})
	ans := a.send(node, http.MethodPost, "/v1/codeq/tasks/claim", workerToken(worker), body, requestTimeout+claimWaitSeconds*time.Second)
	op.Task = decodeTask(&ans)
	if op.Task == nil {
		return a.record(op, ans), nil
	}
	var w wireTask
	_ = json.Unmarshal(ans.body, &w)
	op.Delivery = "d" + strconv.FormatInt(a.count.deliveries.Add(1), 10)
	return a.record(op, ans), &claimed{delivery: op.Delivery, task: *op.Task, poison: w.payload().Poison, sent: op.Start}
}

// NewToken returns a marker for one result submission or one cancel.
func (a *api) NewToken(client string) string {
	return client + "-r" + strconv.FormatInt(a.count.tokens.Add(1), 10)
}

// tokenPrefix sets the markers of the harness apart from what the server writes
// itself where a task or a result says why it ended.
const tokenPrefix = "chaos: "

// Result submits a result for a delivery and records it.
func (a *api) Result(client, node string, worker int, c *claimed, status, token string) Op {
	body := map[string]any{"status": status}
	if status == StatusCompleted {
		body["result"] = map[string]any{"token": token}
	} else {
		body["error"] = tokenPrefix + token
	}
	op := a.followup(KindResult, client, node, worker, c)
	op.ResultStatus, op.Token = status, token
	return a.record(op, a.send(node, http.MethodPost, taskPath(c.task.ID, "result"), workerToken(worker), body, requestTimeout))
}

// Nack reports a failed attempt for a delivery and records it.
func (a *api) Nack(client, node string, worker int, c *claimed, delaySeconds int) Op {
	body := map[string]any{"delaySeconds": delaySeconds, "reason": "chaos"}
	op := a.followup(KindNack, client, node, worker, c)
	return a.record(op, a.send(node, http.MethodPost, taskPath(c.task.ID, "nack"), workerToken(worker), body, requestTimeout))
}

// Abandon gives a delivery back and records it.
func (a *api) Abandon(client, node string, worker int, c *claimed) Op {
	op := a.followup(KindAbandon, client, node, worker, c)
	return a.record(op, a.send(node, http.MethodPost, taskPath(c.task.ID, "abandon"), workerToken(worker), nil, requestTimeout))
}

// Heartbeat asks for the whole lease of a delivery again and records it, with
// whether the server says that somebody has asked to cancel the task.
func (a *api) Heartbeat(client, node string, worker int, c *claimed) Op {
	op := a.followup(KindHeartbeat, client, node, worker, c)
	ans := a.send(node, http.MethodPost, taskPath(c.task.ID, "heartbeat"), workerToken(worker), map[string]any{"extendSeconds": leaseSeconds}, requestTimeout)
	var body struct {
		CancelRequested bool `json:"cancelRequested"`
	}
	if ans.outcome() == Ack {
		// An answer that does not say it is not one, so its outcome is unknown.
		ans.err = json.Unmarshal(ans.body, &body)
	}
	op.CancelRequested = body.CancelRequested
	return a.record(op, ans)
}

func (a *api) followup(kind Kind, client, node string, worker int, c *claimed) Op {
	return a.begin(Op{Kind: kind, Client: client, Node: node, Worker: workerName(worker), Delivery: c.delivery, TaskID: c.task.ID})
}

// Cancel asks to cancel a task and records it. token marks the reason.
func (a *api) Cancel(client, node, id, token string) Op {
	op := a.begin(Op{Kind: KindCancel, Client: client, Node: node, TaskID: id, Token: token})
	ans := a.send(node, http.MethodPost, taskPath(id, "cancel"), producerToken, map[string]any{"reason": tokenPrefix + token}, requestTimeout)
	op.Task = decodeTask(&ans)
	return a.record(op, ans)
}

func taskPath(id, action string) string {
	return "/v1/codeq/tasks/" + url.PathEscape(id) + "/" + action
}

func schedulePath(command string) string { return "/v1/codeq/admin/schedules/" + command }

// ReadSchedule reads the schedule of a command from one node's own store and
// records what it holds.
func (a *api) ReadSchedule(node, command string) Op {
	op := a.begin(Op{Kind: KindSchedule, Client: "schedule", Node: node, Command: command})
	ans := a.send(node, http.MethodGet, schedulePath(command), producerToken, nil, 2*time.Second)
	var view ScheduleView
	if ans.outcome() == Ack && json.Unmarshal(ans.body, &view) == nil {
		op.Schedule = &view
	}
	return a.record(op, ans)
}

// CreateSchedule creates the schedule of a command, one task every second, on
// whichever node accepts the write. The one of commandCatchUp fires every slot
// it missed. No time without a leader that I6 allows reaches its bound of a
// hundred slots.
func (a *api) CreateSchedule(command string, timeout time.Duration) error {
	spec := map[string]any{"cron": "@every 1s", "command": command, "payload": map[string]any{"tick": true}, "maxAttempts": maxAttempts}
	if command == commandCatchUp {
		spec["catchUp"] = map[string]any{"policy": "all", "max": 100}
	}
	return a.untilAccepted(timeout, http.MethodPut, schedulePath(command), spec)
}

// RemoveSchedule deletes the schedule of a command, so that the queues can
// drain.
func (a *api) RemoveSchedule(command string, timeout time.Duration) error {
	return a.untilAccepted(timeout, http.MethodDelete, schedulePath(command), nil)
}

// CreateOrderedTopic makes the queue of commandOrdered an ordered one, through
// whichever node accepts the write.
func (a *api) CreateOrderedTopic(timeout time.Duration) error {
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": maxAttempts, "ordered": true}
	return a.untilAccepted(timeout, http.MethodPut, "/v1/codeq/admin/topics/"+commandOrdered, policy)
}

// untilAccepted sends a write of the operator to each node in turn until one
// answers 2xx.
func (a *api) untilAccepted(timeout time.Duration, method, path string, body any) error {
	deadline := time.Now().Add(timeout)
	for n := 0; ; n++ {
		node := a.cluster.ids[n%len(a.cluster.ids)]
		a.env.throttle()
		ans := a.send(node, method, path, producerToken, body, requestTimeout)
		if ans.outcome() == Ack {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("could not %s %s within %s: status %d: %s", method, path, timeout, ans.status, ans.reason())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func queuePath(command, action string) string {
	return "/v1/codeq/admin/queues/" + command + "/" + action
}

// PauseQueue pauses the queue of a command, or asks since when it is paused,
// and records the request.
func (a *api) PauseQueue(client, node, command string) Op {
	op := a.begin(Op{Kind: KindPauseQueue, Client: client, Node: node, Command: command})
	ans := a.send(node, http.MethodPost, queuePath(command, "pause"), producerToken, nil, requestTimeout)
	if ans.outcome() == Ack {
		var w struct {
			PausedAt *time.Time `json:"pausedAt"`
		}
		if err := json.Unmarshal(ans.body, &w); err != nil || w.PausedAt == nil {
			ans.err = fmt.Errorf("status %d with a body that is not a pause: %.80q", ans.status, ans.body)
		}
		op.PausedAt = w.PausedAt
	}
	return a.record(op, ans)
}

// ResumeQueue ends the pause of a queue and records the request.
func (a *api) ResumeQueue(client, node, command string) Op {
	op := a.begin(Op{Kind: KindResumeQueue, Client: client, Node: node, Command: command})
	return a.record(op, a.send(node, http.MethodPost, queuePath(command, "resume"), producerToken, nil, requestTimeout))
}

// CallbacksOwed asks a node whether its own store holds a callback that has not
// arrived yet. refused says that the cluster does not keep callbacks: not before a
// later cluster version, or not at all.
func (a *api) CallbacksOwed(node string) (owed, refused bool, err error) {
	ans := a.fetch(node, "/v1/codeq/admin/callbacks?state=pending&limit=1")
	switch {
	case ans.err != nil:
		return false, false, ans.err
	case ans.status == http.StatusNotFound || ans.reason() == featureUnavailable:
		return false, true, nil
	case ans.status != http.StatusOK:
		return false, false, fmt.Errorf("list the callbacks of %s: status %d: %s", node, ans.status, ans.reason())
	}
	var page struct {
		Callbacks []json.RawMessage `json:"callbacks"`
	}
	err = json.Unmarshal(ans.body, &page)
	return len(page.Callbacks) > 0, false, err
}

// GetTask reads a task from one node's own store. The bool is false when
// the node answered that it has no such task.
func (a *api) GetTask(node, id string) (Task, bool, error) {
	ans := a.fetch(node, "/v1/codeq/tasks/"+url.PathEscape(id))
	switch {
	case ans.err != nil:
		return Task{}, false, ans.err
	case ans.status == http.StatusNotFound:
		return Task{}, false, nil
	case ans.status != http.StatusOK:
		return Task{}, false, fmt.Errorf("GET task %s on %s: status %d: %s", id, node, ans.status, ans.reason())
	}
	var w wireTask
	if err := json.Unmarshal(ans.body, &w); err != nil {
		return Task{}, false, err
	}
	return w.view(), true, nil
}

// GetTaskAndResult reads a task and its stored result from one node's own
// store. A finished task costs one request: the result route returns both.
// Either pointer is nil when the node has no such task or no result for it.
func (a *api) GetTaskAndResult(node, id string) (*Task, *Result, error) {
	ans := a.fetch(node, taskPath(id, "result"))
	switch {
	case ans.err != nil:
		return nil, nil, ans.err
	case ans.status == http.StatusNotFound:
		t, found, err := a.GetTask(node, id)
		if err != nil || !found {
			return nil, nil, err
		}
		return &t, nil, nil
	case ans.status != http.StatusOK:
		return nil, nil, fmt.Errorf("GET result %s on %s: status %d: %s", id, node, ans.status, ans.reason())
	}
	var w struct {
		Task   wireTask `json:"task"`
		Result struct {
			Status string `json:"status"`
			Error  string `json:"error"`
			Result struct {
				Token string `json:"token"`
			} `json:"result"`
		} `json:"result"`
	}
	if err := json.Unmarshal(ans.body, &w); err != nil {
		return nil, nil, err
	}
	t := w.Task.view()
	token := cmp.Or(w.Result.Result.Token, strings.TrimPrefix(w.Result.Error, tokenPrefix))
	return &t, &Result{Status: w.Result.Status, Token: token, Error: w.Result.Error}, nil
}

// QueueStats reads the counters of one command from one node's own store.
func (a *api) QueueStats(node, command string) (QueueStats, error) {
	ans := a.fetch(node, "/v1/codeq/admin/queues/"+command)
	if ans.err != nil {
		return QueueStats{}, ans.err
	}
	if ans.status != http.StatusOK {
		return QueueStats{}, fmt.Errorf("GET queue %s on %s: status %d: %s", command, node, ans.status, ans.reason())
	}
	var q QueueStats
	return q, json.Unmarshal(ans.body, &q)
}

// ListTasks reads every task one node lists for a command in a queue state.
func (a *api) ListTasks(node, command, state string) ([]Task, error) {
	var out []Task
	cursor := ""
	for {
		path := "/v1/codeq/admin/queues/" + command + "/tasks?limit=500&state=" + state
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		ans := a.fetch(node, path)
		if ans.err != nil {
			return nil, ans.err
		}
		if ans.status != http.StatusOK {
			return nil, fmt.Errorf("list %s %s on %s: status %d: %s", command, state, node, ans.status, ans.reason())
		}
		var page struct {
			Tasks      []wireTask `json:"tasks"`
			NextCursor string     `json:"nextCursor"`
		}
		if err := json.Unmarshal(ans.body, &page); err != nil {
			return nil, err
		}
		for _, w := range page.Tasks {
			out = append(out, w.view())
		}
		if page.NextCursor == "" {
			return out, nil
		}
		cursor = page.NextCursor
	}
}
