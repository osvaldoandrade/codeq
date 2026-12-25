package queuetopic

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// dispatchPolicy is a valid policy with the given dispatch part.
func dispatchPolicy(d Dispatch) Policy {
	return Policy{PriorityTiers: []int{0}, MaxAttempts: 5, DeadLetterTopicRef: testDeadLetter, Dispatch: d}
}

func TestDispatchPolicyIsValidated(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		give  Dispatch
		field string // "" when the policy is valid
	}{
		{"nothing", Dispatch{}, ""},
		{"lowest rate", Dispatch{MaxDispatchPerSecond: 0.001}, ""},
		{"highest rate and burst", Dispatch{MaxDispatchPerSecond: 100000, DispatchBurst: 100000}, ""},
		{"rate below the lowest", Dispatch{MaxDispatchPerSecond: 0.0009}, "maxDispatchPerSecond"},
		{"negative rate", Dispatch{MaxDispatchPerSecond: -1}, "maxDispatchPerSecond"},
		{"rate over the highest", Dispatch{MaxDispatchPerSecond: 100000.5}, "maxDispatchPerSecond"},
		{"negative burst", Dispatch{MaxDispatchPerSecond: 1, DispatchBurst: -1}, "dispatchBurst"},
		{"burst over the highest", Dispatch{MaxDispatchPerSecond: 1, DispatchBurst: 100001}, "dispatchBurst"},
		{"burst of no rate", Dispatch{DispatchBurst: 5}, "dispatchBurst"},
		{"highest limit per key", Dispatch{MaxInFlightPerKey: 10000}, ""},
		{"negative limit per key", Dispatch{MaxInFlightPerKey: -1}, "maxInFlightPerKey"},
		{"limit per key over the highest", Dispatch{MaxInFlightPerKey: 10001}, "maxInFlightPerKey"},
		{"ordered", Dispatch{Ordered: true}, ""},
		{"ordered with the limit it has anyway", Dispatch{Ordered: true, MaxInFlightPerKey: 1}, ""},
		{"ordered with two at a time", Dispatch{Ordered: true, MaxInFlightPerKey: 2}, "maxInFlightPerKey"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			topic, err := New(testPaymentsTenant, testEventsTopic, dispatchPolicy(tc.give), time.Now())
			var refused *ValidationError
			switch {
			case tc.field == "" && (err != nil || topic.Policy.Dispatch != tc.give):
				t.Fatalf("refused, or changed: %+v, %v", topic.Policy.Dispatch, err)
			case tc.field != "" && (!errors.As(err, &refused) || refused.Field != tc.field || refused.Message == ""):
				t.Fatalf("error %v, want %s refused", err, tc.field)
			}
		})
	}
}

// A task of a higher priority would pass those before it, so an ordered queue
// has one priority.
func TestAnOrderedQueueHasOnePriority(t *testing.T) {
	t.Parallel()
	policy := dispatchPolicy(Dispatch{Ordered: true})
	policy.PriorityTiers = []int{3, 5}
	_, err := New(testPaymentsTenant, testEventsTopic, policy, time.Now())
	var refused *ValidationError
	if !errors.As(err, &refused) || refused.Field != "ordered" {
		t.Fatalf("error %v, want ordered refused", err)
	}
	policy.Ordered = false
	if _, err := New(testPaymentsTenant, testEventsTopic, policy, time.Now()); err != nil {
		t.Fatalf("two priorities without an order are refused: %v", err)
	}
}

// The default burst is what the rate allows in one second, and one task at
// least: a queue with a lower rate would never deliver anything.
func TestDispatchBurst(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		give Dispatch
		want float64
	}{
		{Dispatch{MaxDispatchPerSecond: 10}, 10},
		{Dispatch{MaxDispatchPerSecond: 2.5}, 2.5},
		{Dispatch{MaxDispatchPerSecond: 0.2}, 1},
		{Dispatch{MaxDispatchPerSecond: 0.2, DispatchBurst: 7}, 7},
		{Dispatch{MaxDispatchPerSecond: 10, DispatchBurst: 1}, 1},
	} {
		if got := tc.give.Burst(); got != tc.want {
			t.Errorf("%+v has a burst of %v, want %v", tc.give, got, tc.want)
		}
	}
}

// The fields stand next to the others of the policy, so that it reads as one
// object, and a change of one of them is a change of the policy.
func TestDispatchIsPartOfThePolicy(t *testing.T) {
	t.Parallel()
	var policy Policy
	if err := json.Unmarshal([]byte(`{"maxConsumers":3,"maxDispatchPerSecond":0.5,"dispatchBurst":4,"maxInFlightPerKey":2,"ordered":true}`), &policy); err != nil {
		t.Fatal(err)
	}
	if policy.MaxConsumers != 3 || policy.Dispatch != (Dispatch{MaxDispatchPerSecond: 0.5, DispatchBurst: 4, MaxInFlightPerKey: 2, Ordered: true}) {
		t.Fatalf("read as %+v", policy)
	}
	body, err := json.Marshal(dispatchPolicy(Dispatch{}))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"priorityTiers":[0],"maxAttempts":5,"deadLetterTopicRef":"events-dlq"}`; string(body) != want {
		t.Fatalf("a policy that sets none of them is stored as %s, want %s", body, want)
	}
	for _, other := range []Dispatch{
		{DispatchBurst: 4, MaxInFlightPerKey: 2, Ordered: true},
		{MaxDispatchPerSecond: 0.5, MaxInFlightPerKey: 2, Ordered: true},
		{MaxDispatchPerSecond: 0.5, DispatchBurst: 4, Ordered: true},
		{MaxDispatchPerSecond: 0.5, DispatchBurst: 4, MaxInFlightPerKey: 2},
	} {
		if changed := policy; SamePolicy(policy, policy) {
			if changed.Dispatch = other; SamePolicy(policy, changed) {
				t.Errorf("%+v passes for the same policy as %+v", other, policy.Dispatch)
			}
		}
	}
}
