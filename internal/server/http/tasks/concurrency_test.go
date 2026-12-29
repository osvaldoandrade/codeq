package tasks

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	keyConcurrency      = "concurrencyKey"
	keyConcurrencyLimit = "concurrencyLimit"
)

// concurrency is what the scheduler sees of the two fields.
type concurrency struct {
	key   string
	limit int
}

// concurrencyRecorder records the fields of every create, and answers with a task
// that has them or with what domain.ValidateConcurrency says.
func concurrencyRecorder(seen *[]concurrency) *mockSchedulerService {
	return &mockSchedulerService{createFunc: func(ctx context.Context, cmd domain.Command, _ string, _ int, _ string, _ int, _ string, _ string, _ string, _ time.Time, _ int, _ string) (*domain.Task, error) {
		key, limit := coretask.RequestedConcurrency(ctx)
		*seen = append(*seen, concurrency{key, limit})
		if err := domain.ValidateConcurrency(key, limit); err != nil {
			return nil, err
		}
		return &domain.Task{ID: "task-1", Command: cmd, Status: domain.StatusPending, ConcurrencyKey: key, ConcurrencyLimit: limit}, nil
	}}
}

func TestCreateTaskPassesTheConcurrencyFields(t *testing.T) {
	var seen []concurrency
	ctrl := NewCreateTaskController(concurrencyRecorder(&seen))
	create := func(fields map[string]any) (int, map[string]any) {
		t.Helper()
		body := map[string]any{keyCommand: "GENERATE_MASTER", keyPayload: 1}
		for name, value := range fields {
			body[name] = value
		}
		ctx, rec := newTestContext(t, jsonBody(t, body))
		ctrl.Handle(ctx)
		var answer map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		return rec.Code, answer
	}
	for _, tc := range []struct {
		fields map[string]any
		want   concurrency
	}{
		{map[string]any{keyConcurrency: "customer-1", keyConcurrencyLimit: 3}, concurrency{"customer-1", 3}},
		{map[string]any{keyConcurrency: "customer-1"}, concurrency{"customer-1", 0}},
		{nil, concurrency{}},
	} {
		seen = nil
		status, answer := create(tc.fields)
		if status != http.StatusAccepted || !slices.Equal(seen, []concurrency{tc.want}) {
			t.Fatalf("%v: status %d, the scheduler saw %+v; want %+v", tc.fields, status, seen, tc.want)
		}
		key, _ := answer[keyConcurrency].(string)
		limit, _ := answer[keyConcurrencyLimit].(float64)
		if key != tc.want.key || int(limit) != tc.want.limit {
			t.Fatalf("%v: the answer has %v and %v", tc.fields, answer[keyConcurrency], answer[keyConcurrencyLimit])
		}
	}
	if status, answer := create(map[string]any{keyConcurrencyLimit: 3}); status != http.StatusBadRequest || answer["error"] != domain.ErrInvalidRequest.Code {
		t.Fatalf("a limit without a key: status %d, %v", status, answer)
	}
}

func TestBatchCreatePassesTheConcurrencyFieldsOfEachItem(t *testing.T) {
	var seen []concurrency
	ctrl := NewBatchCreateTaskController(concurrencyRecorder(&seen), testLimits)
	item := func(fields map[string]any) map[string]any {
		fields[keyCommand], fields[keyPayload] = "GENERATE_MASTER", 1
		return fields
	}
	ctx, rec := newTestContext(t, jsonBody(t, map[string]any{keyTasks: []map[string]any{
		item(map[string]any{keyConcurrency: "a", keyConcurrencyLimit: 2}),
		item(map[string]any{}),
		item(map[string]any{keyConcurrency: "b"}),
		item(map[string]any{keyConcurrency: "no/slash"}),
	}}))
	ctrl.Handle(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if want := []concurrency{{"a", 2}, {}, {"b", 0}, {"no/slash", 0}}; !slices.Equal(seen, want) {
		t.Fatalf("the scheduler saw %+v, want %+v", seen, want)
	}
	var answer struct {
		Results []batchCreateResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || len(answer.Results) != 4 {
		t.Fatalf("answer %s, %v", rec.Body.String(), err)
	}
	if first, last := answer.Results[0], answer.Results[3]; first.Task == nil || first.Task.ConcurrencyKey != "a" || first.Task.ConcurrencyLimit != 2 ||
		last.Task != nil || last.Error != domain.ErrInvalidRequest.Code {
		t.Fatalf("the answers are %+v and %+v", first, last)
	}
}
