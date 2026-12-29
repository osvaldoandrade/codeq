package topics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/paging"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// subscriptionStore holds the subscription "billing" of the topic "events" when
// stored is set.
type subscriptionStore struct {
	stored *queuetopic.Subscription
	listed string // the last page that was asked for
	err    error
	calls  int
}

func (s *subscriptionStore) UpsertSubscription(_ context.Context, desired queuetopic.Subscription) (queuetopic.Subscription, bool, error) {
	s.calls++
	created := s.stored == nil
	s.stored = &desired
	return desired, created, s.err
}

func (s *subscriptionStore) GetSubscription(_ context.Context, tenantID, topicName, name string) (queuetopic.Subscription, error) {
	s.calls++
	if s.stored == nil {
		return queuetopic.Subscription{}, &queuetopic.SubscriptionNotFoundError{TopicID: queuetopic.PhysicalID(tenantID, topicName), Name: name}
	}
	return *s.stored, s.err
}

func (s *subscriptionStore) Subscriptions(_ context.Context, tenantID, topicName string, limit int, cursor string) (queuetopic.SubscriptionPage, error) {
	s.calls++
	s.listed = fmt.Sprintf("%d of %s of %s behind %q", limit, topicName, tenantID, cursor)
	return queuetopic.SubscriptionPage{Subscriptions: []queuetopic.Subscription{*s.stored}, NextCursor: "next"}, s.err
}

func (s *subscriptionStore) DeleteSubscription(ctx context.Context, _, _, _ string, vacate func(context.Context) error) error {
	s.calls++
	if s.err != nil || s.stored == nil {
		return s.err
	}
	if err := vacate(ctx); err != nil {
		return err
	}
	s.stored = nil
	return nil
}

// waitingTasks counts the tasks that wait in the queue events:billing of the
// tenant payments, by state.
type waitingTasks struct {
	t     *testing.T
	tasks map[domain.QueueState]int
	// arrive is called before each look at a state, held is how many tasks of
	// each state a purge cannot take, and err is what every look fails with.
	arrive func()
	held   int
	err    error
	looked []domain.QueueState
}

func (q *waitingTasks) PurgeQueue(_ context.Context, cmd domain.Command, tenantID string, state domain.QueueState, limit int) (*domain.QueuePurge, error) {
	if cmd != "events:billing" || tenantID != "payments" {
		q.t.Errorf("the service works on the queue %s of %s", cmd, tenantID)
	}
	q.looked = append(q.looked, state)
	if q.arrive != nil {
		q.arrive()
	}
	if q.err != nil {
		return nil, q.err
	}
	n := max(min(q.tasks[state]-q.held, limit), 0)
	q.tasks[state] -= n
	return &domain.QueuePurge{Purged: n, Remaining: q.tasks[state] > 0}, nil
}

func available() error { return nil }

// newSubscriptions returns the service over a stored subscription and tasks,
// and what the service writes to the log.
func newSubscriptions(t *testing.T, tasks map[domain.QueueState]int) (*Subscriptions, *subscriptionStore, *waitingTasks, *strings.Builder) {
	t.Helper()
	log := &strings.Builder{}
	store, queues := &subscriptionStore{}, &waitingTasks{t: t, tasks: tasks}
	service := NewSubscriptions(store, queues, available, slog.New(slog.NewTextHandler(log, nil)), time.Now)
	if _, created, err := service.Upsert(t.Context(), "payments", "events", "billing", subscriptionPolicy(), nil); err != nil || !created {
		t.Fatalf("create the subscription: created=%v, %v", created, err)
	}
	return service, store, queues, log
}

func subscriptionPolicy() queuetopic.Policy {
	return queuetopic.Policy{PriorityTiers: []int{3, 1}, MaxAttempts: 5, DeadLetterTopicRef: testDeadLetterTopic}
}

func TestSubscriptionUseCases(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	store := &subscriptionStore{}
	service := NewSubscriptions(store, nil, available, nil, func() time.Time { return now })
	filter := &queuetopic.Filter{Metadata: map[string]string{"region": "eu"}}

	stored, created, err := service.Upsert(t.Context(), "payments", "events", "billing", subscriptionPolicy(), filter)
	if err != nil || !created || stored.Command != "events:billing" || !stored.CreatedAt.Equal(now) || stored.Filter.Metadata["region"] != "eu" {
		t.Fatalf("Upsert() = %+v, %v, %v", stored, created, err)
	}
	if got, err := service.Get(t.Context(), "payments", "events", "billing"); err != nil || !reflect.DeepEqual(got, stored) {
		t.Fatalf("Get() = %+v, %v", got, err)
	}
	for limit, size := range map[int]int{0: paging.DefaultSize, 7: 7} {
		page, err := service.List(t.Context(), "payments", "events", limit, "last")
		if want := fmt.Sprintf(`%d of events of payments behind "last"`, size); err != nil || store.listed != want {
			t.Fatalf("List() with a limit of %d: asked for %s, %v; want %s", limit, store.listed, err, want)
		}
		if len(page.Subscriptions) != 1 || page.NextCursor != "next" {
			t.Fatalf("List() = %+v, want the page of the store", page)
		}
	}

	calls := store.calls
	if _, err := service.List(t.Context(), "payments", "events", paging.MaxSize+1, ""); !errors.Is(err, domain.ErrInvalidListLimit) {
		t.Errorf("List() of too large a page: %v", err)
	}
	var refused *queuetopic.ValidationError
	for name, call := range map[string]func() error{
		"Upsert": func() error {
			_, _, err := service.Upsert(t.Context(), "payments", "events", "bad:name", subscriptionPolicy(), nil)
			return err
		},
		"Get":    func() error { _, err := service.Get(t.Context(), "payments", "events", "bad:name"); return err },
		"List":   func() error { _, err := service.List(t.Context(), "payments", "bad.topic", 0, ""); return err },
		"Delete": func() error { return service.Delete(t.Context(), "payments", "events", "bad:name", "ops", true) },
	} {
		if err := call(); !errors.As(err, &refused) {
			t.Errorf("%s of a bad name: %v", name, err)
		}
	}
	if store.calls != calls {
		t.Errorf("the store was asked about a bad name or for a bad page")
	}
}

func TestSubscriptionsWaitForTheCluster(t *testing.T) {
	t.Parallel()
	waiting := errors.New("the cluster is being upgraded")
	store := &subscriptionStore{}
	service := NewSubscriptions(store, nil, func() error { return waiting }, nil, time.Now)
	_, _, put := service.Upsert(t.Context(), "payments", "events", "billing", subscriptionPolicy(), nil)
	_, get := service.Get(t.Context(), "payments", "events", "billing")
	_, list := service.List(t.Context(), "payments", "events", 0, "")
	for name, err := range map[string]error{
		"Available": service.Available(), "Upsert": put, "Get": get, "List": list,
		"Delete": service.Delete(t.Context(), "payments", "events", "billing", "ops", true),
	} {
		if !errors.Is(err, waiting) {
			t.Errorf("%s = %v", name, err)
		}
	}
	if store.calls != 0 {
		t.Error("the store was asked before the cluster is ready")
	}
}

func TestDeleteSubscription(t *testing.T) {
	t.Parallel()
	const many = 2*purgeStep + 1
	for _, tc := range []struct {
		name    string
		tasks   map[domain.QueueState]int
		purge   bool
		deleted bool
		// log is what the line about the deletion says, if there is one.
		log string
	}{
		{"nothing waits", nil, false, true, "purged=0 complete=true"},
		{"nothing waits, with purge", nil, true, true, "purged=0 complete=true"},
		{"a ready task", map[domain.QueueState]int{domain.QueueStateReady: 1}, false, false, ""},
		{"a delayed task", map[domain.QueueState]int{domain.QueueStateDelayed: 1}, false, false, ""},
		{"a dead letter", map[domain.QueueState]int{domain.QueueStateDLQ: 1}, false, false, ""},
		{"a task that a worker holds", map[domain.QueueState]int{domain.QueueStateInProgress: 1}, false, true, "purged=0 complete=true"},
		{"many tasks, with purge", map[domain.QueueState]int{domain.QueueStateReady: many, domain.QueueStateDelayed: 1, domain.QueueStateDLQ: many}, true, true, "purged=1027 complete=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.tasks == nil {
				tc.tasks = map[domain.QueueState]int{}
			}
			service, store, _, log := newSubscriptions(t, tc.tasks)
			err := service.Delete(t.Context(), "payments", "events", "billing", "ops", tc.purge)
			var inUse *queuetopic.SubscriptionInUseError
			if deleted := store.stored == nil; deleted != tc.deleted || deleted != (err == nil) || err != nil && (!errors.As(err, &inUse) || inUse.TopicID != "payments.events" || inUse.Name != "billing" || inUse.Purging) {
				t.Fatalf("Delete() = %v, deleted: %v", err, deleted)
			}
			if (log.Len() > 0) != (tc.log != "") || !strings.Contains(log.String(), tc.log) || tc.log != "" && !strings.Contains(log.String(), "by=ops") {
				t.Errorf("log = %q, want %q", log, tc.log)
			}
			if err := service.Delete(t.Context(), "payments", "events", "billing", "ops", tc.purge); tc.deleted && err != nil {
				t.Errorf("the second Delete() = %v", err)
			}
		})
	}
}

// The audit trail has a deletion that deleted something, and nothing about a
// subscription that is gone already, however often a controller deletes it.
func TestDeletingWhatIsGoneIsNoAction(t *testing.T) {
	t.Parallel()
	service, _, _, _ := newSubscriptions(t, map[domain.QueueState]int{})
	for _, tc := range []struct {
		name string
		want audit.Verdict
	}{{"it is there", audit.Owed}, {"it is gone", audit.Silent}} {
		entry := audit.Open(audit.Subject{Action: audit.SubscriptionDelete}, true, time.Now)
		if err := service.Delete(audit.NewContext(t.Context(), entry), "payments", "events", "billing", "ops", true); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if record, verdict := entry.Close(audit.Answer{}); verdict != tc.want {
			t.Errorf("%s: verdict %d for %+v, want %d", tc.name, verdict, record, tc.want)
		}
	}
}

// A purge ends when the time is up, also when tasks arrive as fast as it deletes
// them, and says so. What a claim has in hand for a moment only holds it up.
func TestDeleteSubscriptionPurgesForABoundedTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, store, queues, log := newSubscriptions(t, map[domain.QueueState]int{})
		queues.arrive = func() { queues.tasks[domain.QueueStateReady] += purgeStep + 1 }
		start := time.Now()
		err := service.Delete(t.Context(), "payments", "events", "billing", "ops", true)
		var inUse *queuetopic.SubscriptionInUseError
		if !errors.As(err, &inUse) || !inUse.Purging || store.stored == nil {
			t.Fatalf("Delete() = %v", err)
		}
		if took := time.Since(start); took < purgeTime || took > purgeTime+time.Second {
			t.Errorf("it took %s", took)
		}
		if !strings.Contains(log.String(), "complete=false") {
			t.Errorf("log = %q", log)
		}

		queues.tasks[domain.QueueStateReady] = 2
		start = time.Now()
		queues.arrive = func() {
			queues.held = 1
			if time.Since(start) >= time.Second {
				queues.held = 0
			}
		}
		if err := service.Delete(t.Context(), "payments", "events", "billing", "ops", true); err != nil || store.stored != nil {
			t.Fatalf("Delete() while a claim holds a task for a second = %v", err)
		}
	})
}

func TestDeleteSubscriptionStopsAtAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fault := errors.New("storage failed")
		service, store, queues, _ := newSubscriptions(t, map[domain.QueueState]int{domain.QueueStateReady: 1})
		queues.err = fault
		if err := service.Delete(t.Context(), "payments", "events", "billing", "ops", true); !errors.Is(err, fault) || store.stored == nil {
			t.Fatalf("Delete() = %v", err)
		}
		if len(queues.looked) != 1 {
			t.Errorf("it went on after the failure: %v", queues.looked)
		}
		queues.err = nil
		queues.held = 1
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := service.Delete(ctx, "payments", "events", "billing", "ops", true); !errors.Is(err, context.DeadlineExceeded) || store.stored == nil {
			t.Fatalf("Delete() of a caller that left = %v", err)
		}
		store.err = fault
		if err := service.Delete(t.Context(), "payments", "events", "billing", "ops", true); !errors.Is(err, fault) {
			t.Fatalf("Delete() = %v", err)
		}
	})
}

// A task that becomes ready while the service looks is seen: the service looks at
// the states in the order in which a task goes through them.
func TestDeleteSubscriptionMeetsATaskThatMoves(t *testing.T) {
	t.Parallel()
	service, store, queues, _ := newSubscriptions(t, map[domain.QueueState]int{domain.QueueStateDelayed: 1})
	queues.arrive = func() {
		if len(queues.looked) == 1 && queues.looked[0] == domain.QueueStateDelayed {
			queues.tasks[domain.QueueStateReady], queues.tasks[domain.QueueStateDelayed] = 1, 0
		}
	}
	if err := service.Delete(t.Context(), "payments", "events", "billing", "ops", false); err == nil || store.stored == nil {
		t.Fatalf("Delete() = %v with a task that became ready", err)
	}
}
