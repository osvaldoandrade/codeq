package worker

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// progressBackend keeps the progress of a task that somebody has asked to cancel.
type progressBackend struct {
	failingBackend
	kept []string
}

func (b *progressBackend) ReportProgress(_ context.Context, _, _, _ string, progress json.RawMessage) (bool, error) {
	b.kept = append(b.kept, string(progress))
	return true, nil
}

// TestAWorkerReportsProgress: the server keeps the value as it does over HTTP, and
// the ack says that somebody has asked to cancel the task.
func TestAWorkerReportsProgress(t *testing.T) {
	sess, backend := scopedSession(t), &progressBackend{}
	srv := &Server{Scheduler: backend}
	got := ask(t, srv, sess, &workerv1.Progress{TaskId: scopeTask, Value: []byte(`{ "done": 3, "total": 10 }`)}).GetProgressAck()
	if want := (&workerv1.ProgressAck{TaskId: scopeTask, Ok: true, CancelRequested: true}); !proto.Equal(got, want) {
		t.Errorf("answered with %v, want %v", got, want)
	}
	if want := []string{`{"done":3,"total":10}`}; !slices.Equal(backend.kept, want) {
		t.Errorf("the scheduler got %q, want %q", backend.kept, want)
	}
}

func TestAProgressThatTheHTTPAPIRefusesIsRefusedInItsAck(t *testing.T) {
	sess, backend := scopedSession(t), &progressBackend{}
	srv := &Server{Scheduler: backend}
	for name, tc := range map[string]struct {
		value string
		want  *domain.Error
	}{
		"none":      {"", domain.ErrInvalidRequest},
		"null":      {"null", domain.ErrInvalidRequest},
		"not JSON":  {"half way", domain.ErrInvalidRequest},
		"too large": {`"` + strings.Repeat("x", coretask.MaxProgress) + `"`, domain.ErrPayloadTooLarge},
	} {
		ack := ask(t, srv, sess, &workerv1.Progress{TaskId: scopeTask, Value: []byte(tc.value)}).GetProgressAck()
		if ack.GetOk() || ack.GetTaskId() != scopeTask || ack.GetRefusal().GetCode() != tc.want.Code {
			t.Errorf("%s: answered with %v, want a refusal with the code %s", name, ack, tc.want.Code)
		}
	}
	if len(backend.kept) != 0 {
		t.Errorf("the scheduler got %q", backend.kept)
	}
}
