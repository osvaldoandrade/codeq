package producerclient

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

const tasksPath = "/v1/codeq/tasks"

// overHTTP is the transport of a client without a stream.
type overHTTP struct{ api *remote.HTTP }

// The bodies that the client sends.
type (
	createBody struct {
		Command          string            `json:"command"`
		Payload          json.RawMessage   `json:"payload"`
		Priority         int               `json:"priority,omitempty"`
		Webhook          string            `json:"webhook,omitempty"`
		MaxAttempts      int               `json:"maxAttempts,omitempty"`
		MaxDeferrals     int               `json:"maxDeferrals,omitempty"`
		RunAt            string            `json:"runAt,omitempty"`
		DelaySeconds     int               `json:"delaySeconds,omitempty"`
		ExpiresAt        string            `json:"expiresAt,omitempty"`
		TaskID           string            `json:"taskId,omitempty"`
		IdempotencyKey   string            `json:"idempotencyKey,omitempty"`
		DeduplicationKey string            `json:"deduplicationKey,omitempty"`
		ConcurrencyKey   string            `json:"concurrencyKey,omitempty"`
		ConcurrencyLimit int               `json:"concurrencyLimit,omitempty"`
		Metadata         map[string]string `json:"metadata,omitempty"`
		TraceParent      string            `json:"traceParent,omitempty"`
		TraceState       string            `json:"traceState,omitempty"`
	}
	batchBody struct {
		Tasks []createBody `json:"tasks"`
	}
	cancelBody struct {
		Reason string `json:"reason,omitempty"`
	}
)

func bodyOf(r *create) createBody {
	return createBody{
		Command: r.Command, Payload: r.Payload, Priority: r.Priority, Webhook: r.Webhook,
		MaxAttempts: r.MaxAttempts, MaxDeferrals: r.MaxDeferrals,
		RunAt: stamp(r.RunAt), DelaySeconds: r.DelaySeconds, ExpiresAt: stamp(r.ExpiresAt),
		TaskID: r.TaskID, IdempotencyKey: r.IdempotencyKey, DeduplicationKey: r.DeduplicationKey,
		ConcurrencyKey: r.ConcurrencyKey, ConcurrencyLimit: r.ConcurrencyLimit,
		Metadata: r.Metadata, TraceParent: r.TraceParent, TraceState: r.TraceState,
	}
}

// stamp returns t as the API reads it, and nothing for no time.
func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// encoded returns the JSON of one of the bodies above. They hold nothing that has none. A
// payload stays as it is: "<" would become "\u003c" otherwise, which is six times as long.
func encoded(body any) []byte {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(body)
	return out.Bytes()
}

func (t *overHTTP) nodes() *remote.Addresses { return t.api.Nodes() }

func (t *overHTTP) create(ctx context.Context, creates []*create) error {
	if len(creates) == 1 {
		return t.createOne(ctx, creates[0])
	}
	batch := batchBody{Tasks: make([]createBody, len(creates))}
	for i, r := range creates {
		batch.Tasks[i] = bodyOf(r)
	}
	answer, err := t.api.Try(ctx, remote.Request{Method: http.MethodPost, Path: tasksPath + "/batch", Body: encoded(batch)})
	if err != nil {
		return err
	}
	var got struct {
		Results []batchItem `json:"results"`
	}
	if err := answer.Decode(&got); err != nil {
		return wrongAnswer("%s: %w", answer.Node, err)
	}
	if len(got.Results) != len(creates) {
		return wrongAnswer("%s has answered %d of %d creates", answer.Node, len(got.Results), len(creates))
	}
	for i, item := range got.Results {
		creates[i].answered(item.Task.ID, item.err(answer.Node))
	}
	if notHere(creates) {
		t.api.Nodes().Leave(answer.Node)
	}
	return nil
}

// batchItem is the answer to one create of a batch: a task, or why there is none.
type batchItem struct {
	Task struct {
		ID string `json:"id"`
	} `json:"task"`
	domain.Error
}

func (i *batchItem) err(node string) error {
	switch {
	case i.Code != "":
		return &domain.Error{Code: i.Code, Message: i.Message}
	case i.Task.ID == "":
		return wrongAnswer("%s has answered a create without a task", node)
	default:
		return nil
	}
}

// createOne has an answer of its own for a create, with a status and with how long to wait.
func (t *overHTTP) createOne(ctx context.Context, r *create) error {
	answer, err := t.api.Try(ctx, remote.Request{Method: http.MethodPost, Path: tasksPath, Body: encoded(bodyOf(r))})
	if err != nil {
		return err
	}
	var task struct {
		ID string `json:"id"`
	}
	if err := answer.Decode(&task); err != nil {
		return wrongAnswer("%s: %w", answer.Node, err)
	}
	if task.ID == "" {
		return wrongAnswer("%s has answered a create without a task", answer.Node)
	}
	r.answered(task.ID, nil)
	return nil
}

func (t *overHTTP) cancel(ctx context.Context, taskID, reason string) (domain.TaskStatus, error) {
	answer, err := t.api.Do(ctx, remote.Request{Method: http.MethodPost, Path: pathOf(taskID) + "/cancel", Body: encoded(cancelBody{Reason: reason})})
	if err != nil {
		return "", err
	}
	var task struct {
		Status domain.TaskStatus `json:"status"`
	}
	if err := answer.Decode(&task); err != nil {
		return "", wrongAnswer("%s: %w", answer.Node, err)
	}
	return task.Status, nil
}

// close does nothing: the connections belong to the client.
func (t *overHTTP) close() {}
