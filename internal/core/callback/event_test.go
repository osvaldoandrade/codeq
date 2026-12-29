package callback

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var (
	created = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	claimed = created.Add(time.Minute)
	ended   = created.Add(2 * time.Minute)
)

// held is a task in the hands of a worker.
func held() domain.Task {
	at := claimed
	return domain.Task{
		ID: "t-1", TenantID: "acme", Command: "invoice.send", Payload: `{"secret":"payload"}`,
		Webhook: "https://user:pw@receiver.example/hook?token=s3cret", Metadata: map[string]string{"owner": "billing"},
		Status: domain.StatusInProgress, Attempts: 2, Deferrals: 1, WorkerID: "w-1",
		CreatedAt: created, UpdatedAt: claimed.Add(time.Second), ClaimedAt: &at,
	}
}

func TestTypeOf(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status domain.TaskStatus
		reason string
		want   Type
	}{
		{domain.StatusCompleted, "", TaskCompleted},
		{domain.StatusFailed, task.ReasonFailedResult, TaskFailed},
		{domain.StatusFailed, task.ReasonNotRetryable, TaskFailed},
		{domain.StatusFailed, task.ReasonMaxAttempts, TaskDeadLettered},
		{domain.StatusFailed, task.ReasonLeaseExpired, TaskDeadLettered},
		{domain.StatusFailed, task.ReasonMaxDeferrals, TaskDeadLettered},
		{domain.StatusCancelled, "", TaskCancelled},
		{StatusExpired, "", TaskExpired},
	} {
		if got := TypeOf(tc.status, tc.reason); got != tc.want {
			t.Errorf("a task that ends %s because of %q is the event %s, want %s", tc.status, tc.reason, got, tc.want)
		}
	}
}

// TestEveryReasonHasAnEvent: whoever adds a reason for which a task fails has to
// say which event it is.
func TestEveryReasonHasAnEvent(t *testing.T) {
	t.Parallel()
	// The error of an attempt that the server took back. No task ends with it.
	noEnd := task.ReasonUndelivered
	files, err := filepath.Glob(filepath.Join("..", "task", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{}
	for _, file := range files {
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(node ast.Node) bool {
			spec, ok := node.(*ast.ValueSpec)
			if !ok || len(spec.Values) != 1 || !strings.HasPrefix(spec.Names[0].Name, "Reason") {
				return true
			}
			if literal, ok := spec.Values[0].(*ast.BasicLit); ok {
				value, _ := strconv.Unquote(literal.Value)
				reasons[value] = spec.Names[0].Name
			}
			return true
		})
	}
	delete(reasons, noEnd)
	known := slices.Sorted(maps.Keys(failures))
	if found := slices.Sorted(maps.Keys(reasons)); !slices.Equal(found, known) {
		t.Fatalf("internal/core/task has the reasons %q and events are decided for %q", found, known)
	}
}

func TestAnEventSaysHowTheTaskEnded(t *testing.T) {
	t.Parallel()
	brt := time.FixedZone("BRT", -3*3600)
	done := held()
	id := EventID(&done)
	done.Status = domain.StatusCompleted
	// A number has every digit that the worker wrote (2^53+1 is no float64), and
	// the text is as it was.
	payload := map[string]any{"b": json.Number("9007199254740993"), "a": "<&>"}
	result := domain.ResultRecord{
		TaskID: done.ID, Status: domain.StatusCompleted, Result: payload,
		Artifacts: []domain.ArtifactOut{{Name: "log", URL: "https://files.example/log"}}, CompletedAt: ended.Add(-time.Millisecond).In(brt),
	}
	body, err := NewEvent(id, &done, "", &result, ended.In(brt)).Body()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":"` + id + `","type":"task.completed","occurredAt":"2026-12-25T10:02:00Z","tenantId":"acme",` +
		`"task":{"id":"t-1","command":"invoice.send","status":"COMPLETED","attempts":2,"deferrals":1,"metadata":{"owner":"billing"}},` +
		`"result":{"a":"<&>","b":9007199254740993},"error":"","artifacts":[{"name":"log","url":"https://files.example/log"}],` +
		`"taskId":"t-1","eventType":"invoice.send","status":"COMPLETED","completedAt":"2026-12-25T07:01:59.999-03:00"}`
	if string(body) != want {
		t.Fatalf("the body is\n%s\nwant\n%s", body, want)
	}
	for _, secret := range []string{"secret", "s3cret", "pw@", "receiver"} {
		if strings.Contains(string(body), secret) {
			t.Errorf("the body tells %q", secret)
		}
	}
}

// TestAnEventWithoutAResult: the body of a dead letter has every field that the
// body of a result has.
func TestAnEventWithoutAResult(t *testing.T) {
	t.Parallel()
	dead := held()
	id := EventID(&dead)
	dead.Status, dead.Error, dead.Metadata = domain.StatusFailed, "boom", nil
	body, err := NewEvent(id, &dead, task.ReasonMaxAttempts, nil, ended).Body()
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	for field, want := range map[string]any{
		"type": "task.dead_lettered", "taskId": "t-1", "eventType": "invoice.send", "status": "FAILED", "error": "boom",
		"result": nil, "completedAt": "2026-12-25T10:02:00Z",
	} {
		if value, named := got[field]; !named || value != want {
			t.Errorf("%s is %v (named: %v), want %v", field, value, named, want)
		}
	}
	if artifacts, ok := got["artifacts"].([]any); !ok || len(artifacts) != 0 {
		t.Errorf("a task without artifacts has %v, want an empty list", got["artifacts"])
	}
	if metadata, ok := got["task"].(map[string]any)["metadata"].(map[string]any); !ok || len(metadata) != 0 {
		t.Errorf("a task without metadata has %v, want an empty object", got["task"])
	}
}

// TestAnEventWithoutItsContent: it says which task has ended and how, and nothing
// that the producer or the worker had put into the task. The event itself keeps it.
func TestAnEventWithoutItsContent(t *testing.T) {
	t.Parallel()
	done := held()
	done.Status = domain.StatusFailed
	event := NewEvent("evt-1", &done, task.ReasonFailedResult, &domain.ResultRecord{
		Result: map[string]any{"rows": 7}, Error: "no such account", Artifacts: []domain.ArtifactOut{{Name: "log"}}, CompletedAt: ended,
	}, ended)
	whole, err := event.Body()
	if err != nil {
		t.Fatal(err)
	}
	bare, err := event.WithoutContent().Body()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":"evt-1","type":"task.failed","occurredAt":"2026-12-25T10:02:00Z","tenantId":"acme",` +
		`"task":{"id":"t-1","command":"invoice.send","status":"FAILED","attempts":2,"deferrals":1,"metadata":{}},` +
		`"result":null,"error":"","artifacts":[],"contentExpired":true,` +
		`"taskId":"t-1","eventType":"invoice.send","status":"FAILED","completedAt":"2026-12-25T10:02:00Z"}`
	if string(bare) != want {
		t.Errorf("without its content the event is\n%s\nwant\n%s", bare, want)
	}
	if again, err := event.Body(); err != nil || string(again) != string(whole) || strings.Contains(string(whole), "contentExpired") {
		t.Errorf("the whole event is\n%s, %v\nafterwards, and was\n%s", again, err, whole)
	}
}

// TestArtifactsAreAList: a result that came alone and one of a batch say in
// different ways that there are none, and their receivers do not see that.
func TestArtifactsAreAList(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		artifacts []domain.ArtifactOut
		want      string
	}{
		"none":    {nil, `[]`},
		"no more": {[]domain.ArtifactOut{}, `[]`},
		"two":     {[]domain.ArtifactOut{{Name: "a", URL: "https://files.example/a"}, {Name: "b"}}, `[{"name":"a","url":"https://files.example/a"},{"name":"b","url":""}]`},
	} {
		done := held()
		done.Status = domain.StatusCompleted
		body, err := NewEvent("evt-1", &done, "", &domain.ResultRecord{Artifacts: tc.artifacts}, ended).Body()
		if err != nil || !strings.Contains(string(body), `"artifacts":`+tc.want+`,`) {
			t.Errorf("%s: %s, %v; want the artifacts %s", name, body, err, tc.want)
		}
	}
}

// TestEventIDNamesOneEnd: the ID stays the same for as long as the same end is
// meant, and is another one for every other end.
func TestEventIDNamesOneEnd(t *testing.T) {
	t.Parallel()
	before := held()
	id := EventID(&before)
	for name, change := range map[string]func(*domain.Task){
		"a heartbeat":       func(t *domain.Task) { t.LeaseUntil, t.UpdatedAt = "2026-12-25T11:00:00Z", ended },
		"progress":          func(t *domain.Task) { t.Progress, t.UpdatedAt = json.RawMessage(`1`), ended },
		"a cancel request":  func(t *domain.Task) { task.RequestCancel(t, "why", ended) },
		"another time zone": func(t *domain.Task) { at := t.ClaimedAt.Local(); t.ClaimedAt = &at },
	} {
		same := held()
		if change(&same); EventID(&same) != id {
			t.Errorf("%s changes the ID", name)
		}
	}
	ids := map[string]string{id: "the end of this delivery"}
	for name, change := range map[string]func(*domain.Task){
		"the end of a later delivery":              func(t *domain.Task) { t.Attempts, t.ClaimedAt = 3, &ended },
		"the end after a requeue, as fast as that": func(t *domain.Task) { at := t.ClaimedAt.Add(1); t.Attempts, t.Deferrals, t.ClaimedAt = 2, 1, &at },
		"the end of a delivery after a deferral":   func(t *domain.Task) { t.Deferrals++ },
		"the end while it waits":                   func(t *domain.Task) { t.Status, t.ClaimedAt = domain.StatusPending, nil },
		"a delivery that nobody dated":             func(t *domain.Task) { t.ClaimedAt = nil },
		"another task that got its ID":             func(t *domain.Task) { t.CreatedAt = t.CreatedAt.Add(1) },
		"another task":                             func(t *domain.Task) { t.ID = "t-2" },
	} {
		other := held()
		change(&other)
		if twin, taken := ids[EventID(&other)]; taken {
			t.Errorf("%s has the ID of %s", name, twin)
		}
		ids[EventID(&other)] = name
	}
}

func TestTaskOfReadsTheTaskFromAnID(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"t-1", "0b7f3c1e-6a56-4e6b-9d6e-3b1f7a1c2d3e", "a.b:c@d+e-f", strings.Repeat("x", 200)} {
		ending := held()
		ending.ID = id
		if got, ok := TaskOf(EventID(&ending)); !ok || got != id {
			t.Errorf("the ID of an event of %q names %q, %v", id, got, ok)
		}
	}
	for _, id := range []string{
		"", "evt-", "t-1", "evt-0123456789abcdef", "evt-0123456789abcdef-", "evt-0123456789abcdef-/x", "evt-0123456789abcdeX-t-1",
		"evt-0123456789abcdef0-t-1", "evt-0123456789abcde-t-1", "EVT-0123456789abcdef-t-1", "evt-0123456789abcdef-" + strings.Repeat("x", 201),
	} {
		if got, ok := TaskOf(id); ok {
			t.Errorf("%q names the task %q", id, got)
		}
	}
}

// TestBodyThatDoesNotEncode: a result comes from JSON, so this cannot happen to
// one that a worker sends. It must not pass for an event all the same.
func TestBodyThatDoesNotEncode(t *testing.T) {
	t.Parallel()
	if body, err := (Event{Result: map[string]any{"f": func() {}}}).Body(); err == nil {
		t.Fatalf("a function was encoded as %s", body)
	}
}
