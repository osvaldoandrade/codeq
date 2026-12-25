package worker

import (
	"encoding/json"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestAWorkerGetsEveryFieldOfATask that the message has.
func TestAWorkerGetsEveryFieldOfATask(t *testing.T) {
	var (
		created = time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		updated = created.Add(time.Minute)
		claimed = created.Add(2 * time.Minute)
		leased  = created.Add(3*time.Minute + 250*time.Millisecond)
		expires = created.Add(time.Hour)
		failed  = created.Add(-time.Hour)
	)
	got := taskToProto(&domain.Task{
		ID: "t-1", TenantID: "acme", Command: "render", Payload: `{"n":1}`, Priority: 7, Webhook: "https://hooks.example/1",
		Status: domain.StatusInProgress, WorkerID: "w-1", LeaseUntil: "2026-12-28T10:03:00.25Z", ClaimedAt: &claimed,
		Attempts: 2, MaxAttempts: 5, Deferrals: 3, MaxDeferrals: 9,
		Metadata: map[string]string{"owner": "billing"}, TraceParent: "parent", TraceState: "state",
		ConcurrencyKey: "customer-7", ConcurrencyLimit: 4, DeduplicationKey: "nightly",
		MessageID: "order-1", Subscription: "billing",
		Progress:  json.RawMessage(`{"done":3}`),
		CreatedAt: created, UpdatedAt: updated, ExpiresAt: &expires,
		DeadLetter: &domain.DeadLetter{SourceCommand: "encode", TaskID: "t-0", Attempts: 6, Error: "no disk", FailedAt: failed, Path: []domain.Command{"upload", "scan"}},
	})
	want := &workerv1.Task{
		Id: "t-1", TenantId: "acme", Command: "render", Payload: []byte(`{"n":1}`), Priority: 7, Webhook: "https://hooks.example/1",
		Status: "IN_PROGRESS", WorkerId: "w-1", LeaseUntil: timestamppb.New(leased), ClaimedAt: timestamppb.New(claimed),
		Attempts: 2, MaxAttempts: 5, Deferrals: 3, MaxDeferrals: 9,
		Metadata: map[string]string{"owner": "billing"}, TraceParent: "parent", TraceState: "state",
		ConcurrencyKey: "customer-7", ConcurrencyLimit: 4, DeduplicationKey: "nightly",
		MessageId: "order-1", Subscription: "billing",
		Progress:  []byte(`{"done":3}`),
		CreatedAt: timestamppb.New(created), UpdatedAt: timestamppb.New(updated), ExpiresAt: timestamppb.New(expires),
		DeadLetter: &workerv1.DeadLetter{SourceCommand: "encode", TaskId: "t-0", Attempts: 6, Error: "no disk", FailedAt: timestamppb.New(failed), Path: []string{"upload", "scan"}},
	}
	if !proto.Equal(got, want) {
		t.Errorf("the worker gets %v, want %v", got, want)
	}
	for _, message := range []protoreflect.Message{want.ProtoReflect(), want.DeadLetter.ProtoReflect()} {
		fields := message.Descriptor().Fields()
		for i := range fields.Len() {
			if !message.Has(fields.Get(i)) {
				t.Errorf("this test does not say what a worker gets in %s", fields.Get(i).FullName())
			}
		}
	}
}

// TestAWorkerGetsNoFieldThatATaskDoesNotHave: an absent time is absent, and not the
// year 1970.
func TestAWorkerGetsNoFieldThatATaskDoesNotHave(t *testing.T) {
	if got, want := taskToProto(&domain.Task{ID: "t-1"}), (&workerv1.Task{Id: "t-1"}); !proto.Equal(got, want) {
		t.Errorf("the worker gets %v, want %v", got, want)
	}
}
