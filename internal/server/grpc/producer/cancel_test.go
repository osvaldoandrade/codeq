package producer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	cancelTenant = "local-tenant"
	cancelID     = "t-1"
)

// withdrawer is a scheduler that has one task, and cancels it.
type withdrawer struct {
	Scheduler
	task *domain.Task
	// unavailable is why it cancels nothing, and failure why a cancel fails.
	unavailable, failure error
	asked                []coretask.Cancel
	entries              []*audit.Entry // the audit entry of each cancel, or nil
}

func (w *withdrawer) CancellationAvailable() error { return w.unavailable }

func (w *withdrawer) TaskToCancel(_ context.Context, id string) (*domain.Task, error) {
	if w.task == nil || w.task.ID != id {
		return nil, domain.ErrTaskNotFound
	}
	return w.task, nil
}

func (w *withdrawer) CancelTask(ctx context.Context, cancel coretask.Cancel) (*domain.Task, error) {
	w.asked, w.entries = append(w.asked, cancel), append(w.entries, audit.FromContext(ctx))
	if w.failure != nil {
		return nil, w.failure
	}
	cancelled := *w.task
	if cancelled.Status == domain.StatusPending {
		cancelled.Status = domain.StatusCancelled
	}
	return &cancelled, nil
}

func waiting(command, tenantID string) *domain.Task {
	return &domain.Task{ID: cancelID, TenantID: tenantID, Command: domain.Command(command), Status: domain.StatusPending}
}

// fakeTrail notes what it is told about each action, in one line.
type fakeTrail struct {
	opened  []*audit.Entry
	actions []string
}

func (f *fakeTrail) Open(subject audit.Subject) *audit.Entry {
	entry := audit.Open(subject, true, time.Now)
	f.opened = append(f.opened, entry)
	f.actions = append(f.actions, strings.Join([]string{subject.TenantID, subject.Actor, string(subject.Action), subject.Target, subject.RequestID}, "|"))
	return entry
}

func (f *fakeTrail) Finish(_ context.Context, entry *audit.Entry, answer audit.Answer) {
	i := slices.Index(f.opened, entry)
	f.actions[i] += fmt.Sprintf("|code=%s cut=%t", answer.Code, answer.Cut)
}

// askToCancel sends cancel on a stream of a producer with these claims and returns
// the answer.
func askToCancel(t *testing.T, srv *Server, claims *auth.Claims, cancel *producerv1.CancelTask) *producerv1.CancelAck {
	t.Helper()
	srv.Validator = tokenValidator{"tok": claims}
	stream := &fakeStream{ctx: t.Context(), events: []*producerv1.ProducerEvent{
		{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: "tok"}}},
		{Event: &producerv1.ProducerEvent_Cancel{Cancel: cancel}},
	}}
	if err := srv.Stream(stream); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if len(stream.sent) != 2 || stream.sent[1].GetCancelAck() == nil {
		t.Fatalf("the server sent %v, want the hello ack and one cancel ack", stream.sent)
	}
	return stream.sent[1].GetCancelAck()
}

// TestWhoMayCancelWhatOnAStream: as over HTTP. Whoever may create a task may cancel
// it, and codeq:tasks:cancel and an administrator go past the grant for commands.
// Nobody goes past the tenant. The audit trail has what the two of them do, and not
// what a producer does with its tasks.
func TestWhoMayCancelWhatOnAStream(t *testing.T) {
	const reserved = "cf-logs"
	who := func(eventTypes []string, scopes ...string) *auth.Claims {
		return &auth.Claims{Subject: "p", EventTypes: eventTypes, Scopes: scopes, Raw: map[string]any{"tenantId": cancelTenant}}
	}
	role := who(nil)
	role.Raw["role"] = "admin"
	anything := []string{"*"}
	for name, tc := range map[string]struct {
		claims *auth.Claims
		task   *domain.Task
		want   *domain.Error
		audit  bool
	}{
		"a producer, its task":                {who(anything), waiting("render", cancelTenant), nil, false},
		"a producer without a grant":          {who(nil), waiting("render", cancelTenant), nil, false},
		"a producer, a reserved command":      {who(anything), waiting(reserved, cancelTenant), domain.ErrEventTypeNotAllowed, false},
		"a producer with a grant for it":      {who([]string{reserved}), waiting(reserved, cancelTenant), nil, false},
		"a producer with a grant for another": {who([]string{"cf-events"}), waiting(reserved, cancelTenant), domain.ErrEventTypeNotAllowed, false},
		"a producer, another tenant":          {who(anything), waiting("render", "globex"), domain.ErrTaskNotFound, false},
		"a producer, no task":                 {who(anything), nil, domain.ErrTaskNotFound, false},
		"another scope":                       {who(nil, auth.ScopeDLQManage), waiting(reserved, cancelTenant), domain.ErrEventTypeNotAllowed, false},
		"the scope":                           {who(nil, auth.ScopeTasksCancel), waiting(reserved, cancelTenant), nil, true},
		"an administrator by scope":           {who(nil, auth.ScopeAdmin), waiting(reserved, cancelTenant), nil, true},
		"an administrator by role":            {role, waiting(reserved, cancelTenant), nil, true},
		"an administrator, another tenant":    {role, waiting("render", "globex"), domain.ErrTaskNotFound, true},
		"an administrator, no task":           {role, nil, domain.ErrTaskNotFound, true},
	} {
		t.Run(name, func(t *testing.T) {
			tasks, trail := &withdrawer{task: tc.task}, &fakeTrail{}
			srv := New(tasks, nil, nil)
			srv.Audit = trail
			got := askToCancel(t, srv, tc.claims, &producerv1.CancelTask{Seq: 7, TaskId: cancelID, Reason: "withdrawn"})

			want, code := &producerv1.CancelAck{Seq: 7, TaskId: cancelID}, ""
			var asked []coretask.Cancel
			if tc.want != nil {
				want.Refusal, code = refusalOf(tc.want), tc.want.Code
			} else {
				want.Ok, want.Status = true, "CANCELLED"
				asked = []coretask.Cancel{{TaskID: cancelID, TenantID: cancelTenant, Command: tc.task.Command, Reason: "withdrawn"}}
			}
			if !proto.Equal(got, want) {
				t.Errorf("answered with %v, want %v", got, want)
			}
			if !slices.Equal(tasks.asked, asked) {
				t.Errorf("the scheduler was asked %+v, want %+v", tasks.asked, asked)
			}
			var actions []string
			if tc.audit {
				actions = []string{cancelTenant + "|p|task.cancel|" + cancelID + "||code=" + code + " cut=false"}
			}
			if !slices.Equal(trail.actions, actions) {
				t.Errorf("the trail has %q, want %q", trail.actions, actions)
			}
			// The store writes the record together with the cancel, so it has to have
			// the entry.
			if tc.want == nil && (tasks.entries[0] != nil) != tc.audit {
				t.Errorf("the cancel has the entry %v, want one: %t", tasks.entries[0], tc.audit)
			}
		})
	}
}

// TestACancelAckSaysHowTheTaskIsThen: the producer learns whether a worker still has
// the task.
func TestACancelAckSaysHowTheTaskIsThen(t *testing.T) {
	asked := time.Date(2026, 12, 28, 10, 0, 0, 5, time.UTC)
	held := waiting("render", cancelTenant)
	held.Status, held.CancelRequestedAt = domain.StatusInProgress, &asked
	for name, tc := range map[string]struct {
		task *domain.Task
		want *producerv1.CancelAck
	}{
		"it waited":     {waiting("render", cancelTenant), &producerv1.CancelAck{Seq: 7, Ok: true, TaskId: cancelID, Status: "CANCELLED"}},
		"a worker held": {held, &producerv1.CancelAck{Seq: 7, Ok: true, TaskId: cancelID, Status: "IN_PROGRESS", CancelRequestedAt: timestamppb.New(asked)}},
	} {
		srv := New(&withdrawer{task: tc.task}, nil, nil)
		if got := srv.processCancel(t.Context(), &streamSession{tenantID: cancelTenant}, &producerv1.CancelTask{Seq: 7, TaskId: cancelID}); !proto.Equal(got, tc.want) {
			t.Errorf("%s: answered with %v, want %v", name, got, tc.want)
		}
	}
}

// TestACancelIsRefusedWithTheCodeOfTheRESTAPI, and with its wait. What the cluster
// cannot store yet is refused before anybody looks for the task.
func TestACancelIsRefusedWithTheCodeOfTheRESTAPI(t *testing.T) {
	limiter := ratelimit.NewInMemoryLimiter()
	t.Cleanup(func() { _ = limiter.Close() })
	oneCancel := ratelimit.NewAPI(limiter, ratelimit.Bucket{RequestsPerMinute: 1, BurstSize: 1}, ratelimit.Bucket{}, ratelimit.Bucket{})
	if oneCancel.Take(t.Context(), ratelimit.CancelTask, cancelTenant) != nil {
		t.Fatal("the first cancel is over the rate")
	}
	tooLong := domain.ErrInvalidRequest.Withf("'reason' has 1025 bytes, over the limit of 1024")
	for name, tc := range map[string]struct {
		tasks *withdrawer
		rates *ratelimit.API
		want  *producerv1.Refusal
	}{
		"below the cluster version": {
			tasks: &withdrawer{unavailable: domain.ErrFeatureUnavailable},
			want:  &producerv1.Refusal{Code: domain.ErrFeatureUnavailable.Code, Message: domain.ErrFeatureUnavailable.Message},
		},
		"over the rate": {
			tasks: &withdrawer{},
			rates: oneCancel,
			want:  &producerv1.Refusal{Code: domain.ErrRateLimited.Code},
		},
		"it has ended": {
			tasks: &withdrawer{task: waiting("render", cancelTenant), failure: domain.ErrTaskAlreadyFinished},
			want:  &producerv1.Refusal{Code: domain.ErrTaskAlreadyFinished.Code, Message: domain.ErrTaskAlreadyFinished.Message},
		},
		"a reason that is too long": {
			tasks: &withdrawer{task: waiting("render", cancelTenant), failure: tooLong},
			want:  &producerv1.Refusal{Code: tooLong.Code, Message: tooLong.Message},
		},
		"another node leads": {
			tasks: &withdrawer{task: waiting("render", cancelTenant), failure: fmt.Errorf("commit: %w", domain.ErrLeaderUnavailable)},
			want:  &producerv1.Refusal{Code: domain.ErrLeaderUnavailable.Code, Message: domain.ErrLeaderUnavailable.Message, RetryAfter: durationpb.New(time.Second)},
		},
	} {
		srv := New(tc.tasks, nil, nil)
		srv.RateLimits = tc.rates
		got := srv.processCancel(t.Context(), &streamSession{tenantID: cancelTenant}, &producerv1.CancelTask{Seq: 7, TaskId: cancelID})
		if tc.rates != nil {
			// The text names the setting, and the wait depends on the clock.
			why := got.GetRefusal()
			if wait := why.GetRetryAfter().AsDuration(); wait <= 0 || wait > time.Minute || !strings.Contains(why.GetMessage(), "rateLimit.producer") {
				t.Errorf("%s: refused with %v, want the setting and the time until there is a token", name, why)
			}
			tc.want.Message, tc.want.RetryAfter = why.GetMessage(), why.GetRetryAfter()
		}
		if want := (&producerv1.CancelAck{Seq: 7, TaskId: cancelID, Refusal: tc.want}); !proto.Equal(got, want) {
			t.Errorf("%s: answered with %v, want %v", name, got, want)
		}
	}
}

// TestTheTrailHearsWhenNobodyWasAnswered: a stream that ended while the cancel ran is
// no refusal.
func TestTheTrailHearsWhenNobodyWasAnswered(t *testing.T) {
	ctx, hangUp := context.WithCancel(t.Context())
	hangUp()
	trail := &fakeTrail{}
	srv := New(&withdrawer{task: waiting("render", cancelTenant), failure: errors.Join(errors.New("commit"), context.Canceled)}, nil, nil)
	srv.Audit = trail
	srv.processCancel(ctx, &streamSession{tenantID: cancelTenant, subject: "ops", cancelsAny: true}, &producerv1.CancelTask{TaskId: cancelID})
	if len(trail.actions) != 1 || !strings.HasSuffix(trail.actions[0], " cut=true") {
		t.Errorf("the trail has %q, want one action that was cut", trail.actions)
	}
}
